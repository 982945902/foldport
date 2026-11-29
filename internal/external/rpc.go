package external

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
	"unicode/utf8"

	"foldport/internal/pluginrt"
)

const (
	frameLimit     = 16 << 20
	controlTimeout = 5 * time.Second
	invokeTimeout  = 30 * time.Second
)

type request struct {
	Version string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type response struct {
	Version string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error"`
}

type client struct {
	cmd           *exec.Cmd
	stdin, stdout *os.File
	writes        chan []byte
	done, waited  chan struct{}
	stopOnce      sync.Once
	failure       error // published by closing done
	mu            sync.Mutex
	nextID        uint64
	pending       map[uint64]chan response
}

func start(dir string, m manifest) (*client, error) {
	cmd := exec.Command(m.Command, m.Args...)
	cmd.Dir = dir
	// A plugin is trusted local code. Keep the host's environment (including
	// API keys) out of its launch contract. PATH supports env-based shebangs.
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	in, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	reader, out, err := os.Pipe()
	if err != nil {
		writer.Close()
		return nil, err
	}
	defer out.Close()
	cmd.Stdin, cmd.Stdout = in, out
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		writer.Close()
		reader.Close()
		return nil, err
	}
	c := &client{
		cmd: cmd, stdin: writer, stdout: reader, writes: make(chan []byte),
		done: make(chan struct{}), waited: make(chan struct{}), pending: make(map[uint64]chan response),
	}
	go c.writeLoop()
	go c.readLoop()
	go func() {
		// Reap even an idle process immediately. Own the pipes ourselves so
		// Wait cannot truncate a final reply. A surviving inherited descriptor
		// must not keep this generation's reader alive indefinitely.
		_ = cmd.Wait()
		_ = reader.SetReadDeadline(time.Now().Add(time.Second))
		close(c.waited)
	}()
	return c, nil
}

func (c *client) stop(err error) {
	c.stopOnce.Do(func() {
		c.failure = err
		close(c.done)
		_ = c.cmd.Process.Kill()
		_ = c.stdin.Close()
		_ = c.stdout.Close()
	})
}

func (c *client) writeLoop() {
	for {
		select {
		case <-c.done:
			return
		case line := <-c.writes:
			// Limit even a blocked pipe write. A partial frame is fatal.
			if err := c.stdin.SetWriteDeadline(time.Now().Add(controlTimeout)); err != nil {
				c.stop(err)
				return
			}
			if _, err := c.stdin.Write(line); err != nil {
				c.stop(fmt.Errorf("external RPC write: %w", err))
				return
			}
		}
	}
}

func (c *client) readLoop() {
	scanner := bufio.NewScanner(c.stdout)
	scanner.Buffer(make([]byte, 4096), frameLimit+1)
	for scanner.Scan() {
		var r response
		line := scanner.Bytes()
		if !utf8.Valid(line) || pluginrt.Decode(line, &r) != nil || r.Version != "2.0" || r.ID == 0 ||
			(r.Error == nil) == (len(r.Result) == 0) || (r.Error != nil && (r.Error.Code == nil || r.Error.Message == "")) {
			c.stop(errors.New("malformed external RPC response"))
			return
		}
		c.mu.Lock()
		if r.ID > c.nextID {
			c.mu.Unlock()
			c.stop(errors.New("external RPC reply has an unknown ID"))
			return
		}
		// Canceled requests may produce a final response after their caller left.
		if dest := c.pending[r.ID]; dest != nil {
			delete(c.pending, r.ID)
			dest <- r
		}
		c.mu.Unlock()
	}
	if err := scanner.Err(); err != nil {
		c.stop(fmt.Errorf("external RPC read: %w", err))
	} else {
		c.stop(io.EOF)
	}
}

func (c *client) send(ctx context.Context, req request) error {
	line, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(line) > frameLimit {
		return errors.New("external RPC frame exceeds 16 MiB")
	}
	select {
	case <-c.done:
		return c.failure
	case <-ctx.Done():
		return ctx.Err()
	case c.writes <- append(line, '\n'):
		return nil
	}
}

func (c *client) cancelRequest(id uint64) {
	// The caller returns immediately. A blocked child cannot accumulate
	// permanent notification writers. The pipe writer owns request ordering.
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	_ = c.send(ctx, request{Version: "2.0", Method: "$/cancelRequest", Params: map[string]uint64{"id": id}})
}

func (c *client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make(chan response, 1)
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.pending[id] = result
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if err := c.send(ctx, request{Version: "2.0", ID: id, Method: method, Params: params}); err != nil {
		return nil, err
	}
	var reply response
	select {
	case <-ctx.Done():
		go c.cancelRequest(id)
		return nil, ctx.Err()
	case <-c.done:
		// The plugin may have flushed its reply and exited immediately.
		select {
		case reply = <-result:
		default:
			return nil, c.failure
		}
	case reply = <-result:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reply.Error != nil {
		return nil, fmt.Errorf("external %s: RPC error %d: %s", method, *reply.Error.Code, reply.Error.Message)
	}
	return reply.Result, nil
}

func (c *client) acknowledge(ctx context.Context, method string, params any) error {
	r, err := c.call(ctx, method, params)
	if err == nil && !bytes.Equal(r, []byte("null")) {
		return fmt.Errorf("external %s must return null", method)
	}
	return err
}

func (c *client) dispose() error {
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	err := c.acknowledge(ctx, "dispose", struct{}{})
	_ = c.stdin.Close()
	select {
	case <-c.waited:
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		}
	}
	c.stop(errors.New("external plugin disposed"))
	<-c.waited
	return err
}
