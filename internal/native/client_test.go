//go:build agent_telemetry

package native

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	telemetry "agent-telemetry/sdk/go"
)

func TestNativeBackgroundRetry(t *testing.T) {
	var mu sync.Mutex
	var attempts [][]byte
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, data)
		if len(attempts) == 1 {
			// The receiver has the record but the acknowledgement was lost.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "{}")
	}))
	defer receiver.Close()
	t.Setenv("AGENT_TELEMETRY_ENDPOINT", receiver.URL+"/v1/logs")
	c := New([]byte("private-config"))
	type privateKey struct{}
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), privateKey{}, "private-input"))
	child := Background(c.Request(parent, "request-1", "session-1"), context.Background())
	cancel()
	if child.Err() != nil || child.Value(privateKey{}) != nil {
		t.Error("worker inherited request cancellation or unrelated context values")
	}
	Provider(child, "history_summary", "generated", "local", "private/model", 24*time.Millisecond)
	c.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 2 || !bytes.Equal(attempts[0], attempts[1]) {
		t.Fatalf("expected two identical attempts, got %d attempts", len(attempts))
	}
	data := attempts[0]
	if bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte("agent.run.id")) {
		t.Fatal("export contained private data or an invented run ID")
	}
	for _, value := range []string{"request-1", "session-1", "history_summary", "generated", `"intValue":"24"`} {
		if !bytes.Contains(data, []byte(value)) {
			t.Errorf("missing %s", value)
		}
	}
	id := regexp.MustCompile(`"agent\.event\.id","value":\{"stringValue":"([^"]+)"`).FindSubmatch(data)
	if len(id) != 2 {
		t.Fatal("missing event id")
	}
	t.Logf("two attempts with identical event id %s", id[1])
}

func TestNativeSaturatedAndRefused(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var first sync.Once
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() { close(started) })
		<-release
		w.WriteHeader(http.StatusForbidden)
	}))
	defer receiver.Close()
	sdk, err := telemetry.New(telemetry.Config{Component: "foldport.native", Endpoint: receiver.URL, QueueSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	c := Client{sdk}
	defer c.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	ctx := c.Request(context.Background(), "request-2", "")
	Offers(ctx, 1)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("receiver never reached")
	}
	Applied(ctx, 2, "pressure")
	Finished(ctx, false, nil)
	if sdk.Dropped() != 1 {
		t.Fatal("full queue did not reject the third event while the first was blocked")
	}
	unblock()
	if err := sdk.Flush(context.Background()); err != telemetry.ErrExport || sdk.Dropped() != 3 {
		t.Fatalf("refusal: %v, lost %d", err, sdk.Dropped())
	}
}

func TestNativeOffline(t *testing.T) {
	receiver := httptest.NewServer(http.NotFoundHandler())
	receiver.Close()
	t.Setenv("AGENT_TELEMETRY_ENDPOINT", receiver.URL+"/v1/logs")
	c := New([]byte("config"))
	defer c.Close()
	Relay(c.Request(context.Background(), "", ""), "inline", 200)
	if err := c.sdk.Flush(context.Background()); err != telemetry.ErrExport || c.sdk.Dropped() != 1 {
		t.Fatalf("offline: %v, lost %d", err, c.sdk.Dropped())
	}
}
