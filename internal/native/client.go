//go:build agent_telemetry

// Package native provides optional shadow telemetry for the serving generation.
package native

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"regexp"
	"runtime/debug"
	"sync"
	"time"

	telemetry "agent-telemetry/sdk/go"
)

// The SDK fixes resource attributes at construction. One client belongs to a
// generation until both its requests and its background workers have stopped.
type Client struct{ sdk *telemetry.Client }

var token = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._:-]{0,127}$`)

// Use the stamped revision for clean builds. Local, dirty or unstamped builds
// are identified by the executable itself, once per process.
var version = sync.OnceValue(func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		var revision string
		var modified bool
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
		if !modified && token.MatchString(revision) {
			return revision
		}
		if !modified && token.MatchString(info.Main.Version) {
			return info.Main.Version
		}
	}
	path, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	f, err := os.Open(path)
	if err != nil {
		return "unknown"
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "unknown"
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
})

// Fingerprints can be compared across reloads. A process-private key prevents
// testing guesses about sensitive configuration fields against exported hashes.
var configKey = sync.OnceValues(func() ([]byte, error) {
	key := make([]byte, sha256.Size)
	_, err := rand.Read(key)
	return key, err
})

func New(config []byte) Client {
	endpoint := os.Getenv("AGENT_TELEMETRY_ENDPOINT")
	if endpoint == "" {
		return Client{}
	}
	key, err := configKey()
	if err != nil {
		return Client{}
	}
	h := hmac.New(sha256.New, key)
	h.Write(config)
	sdk, err := telemetry.New(telemetry.Config{
		Component: "foldport.native", Version: version(), Endpoint: endpoint,
		ConfigHash: "hmac256:" + hex.EncodeToString(h.Sum(nil)),
	})
	if err != nil {
		return Client{}
	}
	return Client{sdk}
}

func (c Client) Close() {
	if c.sdk != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = c.sdk.Close(ctx)
	}
}

type requestKey struct{}

type request struct {
	sdk *telemetry.Client
	ids context.Context
	id  string
}

func (c Client) Request(ctx context.Context, id, session, run string) context.Context {
	if c.sdk == nil {
		return ctx
	}
	ids := context.Background()
	// Left-pad the gateway's 96-bit request ID to the OTLP trace width.
	// Experimental cache events cannot carry a string request_id in data.
	if len(id) == 24 {
		ids = telemetry.WithTrace(ids, "00000000"+id, "")
	}
	if token.MatchString(session) {
		if run != "" && !token.MatchString(run) {
			run = ""
		}
		ids = telemetry.WithRun(ids, run, session)
	}
	return context.WithValue(ctx, requestKey{}, &request{c.sdk, ids, id})
}

func current(ctx context.Context) *request {
	r, _ := ctx.Value(requestKey{}).(*request)
	return r
}

// Background copies only telemetry attribution. Request payloads, deadlines
// and cancellation remain independent of the worker lifetime.
func Background(parent, child context.Context) context.Context {
	if r := current(parent); r != nil {
		return context.WithValue(child, requestKey{}, r)
	}
	return child
}
