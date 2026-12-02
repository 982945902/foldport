package promptstats

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
)

type completionKey struct{}

// Completion observes upstream bytes without buffering or changing the relay.
// A complete SSE terminal event establishes success even if the client closes
// the connection before the upstream body reaches EOF.
type Completion struct {
	stream, eof, terminal, failed bool
	line                          [192]byte
	length                        int
	event                         streamEvent
	onSuccess                     func()
}

type streamEvent uint8

const (
	noEvent streamEvent = iota
	successEvent
	failureEvent
)

func WithCompletion(ctx context.Context, onSuccess func()) (context.Context, *Completion) {
	c := &Completion{onSuccess: onSuccess}
	return context.WithValue(ctx, completionKey{}, c), c
}

// ObserveResponse attaches only when a measured Responses route asks for it.
func ObserveResponse(r *http.Response) {
	if r.Request == nil || r.StatusCode < 200 || r.StatusCode >= 300 || r.Body == nil || r.Body == http.NoBody {
		return
	}
	c, _ := r.Request.Context().Value(completionKey{}).(*Completion)
	if c == nil {
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	c.stream = media == "text/event-stream"
	r.Body = &observedBody{ReadCloser: r.Body, completion: c}
}

func (c *Completion) Successful() bool {
	if c.stream {
		return c.terminal && !c.failed
	}
	return c.eof
}

type observedBody struct {
	io.ReadCloser
	completion *Completion
}

func (r *observedBody) Read(buf []byte) (int, error) {
	n, err := r.ReadCloser.Read(buf)
	c := r.completion
	if c.stream && n != 0 {
		c.consume(buf[:n])
	}
	if err == io.EOF {
		c.eof = true
	}
	// A client can immediately compact after reading the terminal event.
	if c.onSuccess != nil && c.Successful() {
		onSuccess := c.onSuccess
		c.onSuccess = nil
		onSuccess()
	}
	return n, err
}

func (c *Completion) consume(buf []byte) {
	for len(buf) != 0 {
		end := bytes.IndexByte(buf, '\n')
		if end < 0 {
			c.length += copy(c.line[c.length:], buf)
			return
		}
		c.length += copy(c.line[c.length:], buf[:end])
		line := bytes.TrimSpace(c.line[:c.length])
		switch {
		case c.length == 0 || c.length == 1 && c.line[0] == '\r':
			c.terminal = c.terminal || c.event == successEvent
			c.failed = c.failed || c.event == failureEvent
			c.event = noEvent
		case bytes.HasPrefix(line, []byte("event:")):
			c.event = eventKind(bytes.TrimSpace(line[len("event:"):]))
		case c.event == noEvent && bytes.HasPrefix(line, []byte("data:")):
			c.event = dataEvent(bytes.TrimSpace(line[len("data:"):]))
		}
		c.length = 0
		buf = buf[end+1:]
	}
}

// Some compatible relays omit the event line and emit type first in data.
func dataEvent(data []byte) streamEvent {
	if len(data) == 0 || data[0] != '{' {
		return noEvent
	}
	key, value, found := bytes.Cut(data[1:], []byte{':'})
	if !found || !bytes.Equal(bytes.TrimSpace(key), []byte(`"type"`)) {
		return noEvent
	}
	value = bytes.TrimSpace(value)
	if len(value) == 0 || value[0] != '"' {
		return noEvent
	}
	name, _, found := bytes.Cut(value[1:], []byte{'"'})
	if !found {
		return noEvent
	}
	return eventKind(name)
}

func eventKind(name []byte) streamEvent {
	switch string(name) {
	case "response.completed":
		return successEvent
	case "response.failed", "response.incomplete", "response.cancelled", "error":
		return failureEvent
	default:
		return noEvent
	}
}
