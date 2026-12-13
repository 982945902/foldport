//go:build agent_telemetry

package gateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestNativeRequestReload(t *testing.T) {
	type attribute struct {
		Key   string
		Value struct {
			StringValue, IntValue string
			BoolValue             *bool
		}
	}
	type record struct {
		EventName  string
		TraceID    string
		Attributes []attribute
	}
	type resource struct {
		Resource  struct{ Attributes []attribute }
		ScopeLogs []struct{ LogRecords []record }
	}
	var mu sync.Mutex
	var resources []resource
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		var batch struct{ ResourceLogs []resource }
		if err != nil || json.Unmarshal(data, &batch) != nil || bytes.Contains(data, []byte("private")) {
			t.Error("invalid batch or private request, response or summary data escaped")
		}
		mu.Lock()
		resources = append(resources, batch.ResourceLogs...)
		mu.Unlock()
		io.WriteString(w, "{}")
	}))
	defer receiver.Close()
	t.Setenv("AGENT_TELEMETRY_ENDPOINT", receiver.URL+"/v1/logs")

	offer := make(chan string, 1)
	resume := make(chan struct{})
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-Omp-Run-Id") != "" {
			t.Error("private run reached the old provider")
		}
		body, _ := io.ReadAll(r.Body)
		offer <- string(regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`).Find(body))
		<-resume
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Foldport-Omp-Candidates", "1")
		io.WriteString(w, "event: response.completed\ndata: {\"response\":{\"usage\":{\"input_tokens_details\":{\"cached_tokens\":64}}}}\n\n")
	}))
	defer old.Close()
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-Omp-Run-Id") != "" {
			t.Error("private run reached the new provider")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: response.failed\ndata: {\"error\":\"private-failure\"}\n\n")
	}))
	defer next.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	configure := func(url string) {
		t.Helper()
		data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
		  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"history","config":{"author":"model","trigger_bytes":500,"keep_recent":1,"block_bytes":150}},{"use":"mcp"}],
		  "workflows":{"manual":{"nodes":[{"id":"fold","op":"history.project"}],"output":"fold"}},
		  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"manual"},"POST /mcp":{"endpoint":"mcp"}}
		}}}`, url)
		if err := os.WriteFile(config, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configure(old.URL)
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	request := func(path, session, body string) string {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Host = "localhost"
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("X-Foldport-Request-Kind", "main")
		r.Header.Set("X-Foldport-Omp-Run-Id", "run-"+session)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", session)
		r.Header.Set("Authorization", "Bearer private-key")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		id := w.Header().Get("X-Foldport-Request-ID")
		if w.Code != 200 || id == "" || w.Header().Get("X-Foldport-Omp-Candidates") != "" {
			t.Errorf("unexpected gateway response for %s, status %d", session, w.Code)
		}
		return id
	}
	input := fmt.Sprintf(`{"model":"private-model","stream":true,"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport short offers"}],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":"protected boundary"},{"role":"assistant","content":%q},{"role":"user","content":"next"}]}`, strings.Repeat("private-left ", 90), strings.Repeat("private-right ", 90))
	done := make(chan string, 1)
	go func() { done <- request("/v1/responses", "before", input) }()
	var offerID string
	select {
	case offerID = <-offer:
	case <-done:
		t.Fatal("request failed before reaching relay")
	}
	configure(next.URL)
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}
	unblock()
	before := <-done
	after := request("/v1/responses", "after", `{"stream":true,"input":[{"role":"user","content":"private-query"}]}`)
	submit := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_submit_summary","arguments":{"summaries":[{"offer_id":%q,"summary":"The private-note contains synthetic observations from the earlier source material."}]}}}`, offerID)
	applied := request("/mcp", "before", submit)
	request("/mcp", "before", submit)
	srv.Close()

	values := func(attrs []attribute) map[string]string {
		m := make(map[string]string)
		for _, a := range attrs {
			m[a.Key] = a.Value.StringValue + a.Value.IntValue
			if a.Value.BoolValue != nil {
				m[a.Key] = fmt.Sprint(*a.Value.BoolValue)
			}
		}
		return m
	}
	mu.Lock()
	defer mu.Unlock()
	var hitHash string
	hashes := map[string]string{}
	seen := map[string]int{}
	for _, batch := range resources {
		attrs := values(batch.Resource.Attributes)
		hash := attrs["agent.config.hash"]
		if hash == "" || attrs["service.name"] != "foldport.native" || attrs["service.version"] == "" || attrs["service.version"] == "unknown" {
			t.Fatal("missing generation or build attribution")
		}
		for _, scope := range batch.ScopeLogs {
			for _, event := range scope.LogRecords {
				a := values(event.Attributes)
				id := a["agent.data.request_id"]
				session := a["agent.session.id"]
				wantRun := ""
				if event.TraceID == "00000000"+before {
					wantRun = "run-before"
				} else if event.TraceID == "00000000"+after {
					wantRun = "run-after"
				}
				if a["agent.run.id"] != wantRun {
					t.Fatalf("%s run = %q, want %q", event.EventName, a["agent.run.id"], wantRun)
				}
				if event.EventName == "experimental.foldport.cache" {
					if hitHash != "" || session != "before" || event.TraceID != "00000000"+before || a["agent.data.hit"] != "true" {
						t.Fatal("unexpected cache observation")
					}
					hitHash = hash
					continue
				}
				if event.TraceID != "00000000"+id {
					t.Fatal("request events cannot be joined to their cache observations")
				}
				if (id == after && session != "after") || (id != after && session != "before") || id == "" {
					t.Fatal("incorrect request correlation")
				}
				if prior := hashes[id]; prior != "" && prior != hash {
					t.Fatal("request changed generations during reload")
				}
				hashes[id] = hash
				key := event.EventName
				if key == "foldport.provider_call" {
					key = a["agent.data.operation"] + "/" + a["agent.data.result"]
				}
				seen[id+key]++
				t.Logf("request=%s event=%s id=%s hash=%s", id, key, a["agent.event.id"], hash)
			}
		}
	}
	if len(hashes) != 3 || hashes[before] == hashes[after] || hitHash != hashes[before] || hashes[applied] != hashes[after] {
		t.Error("wrong generation, repeated application or missing cache hit")
	}
	for _, key := range []string{before + "relay/http_200", before + "responses/completed", before + "foldport.offers_issued", after + "relay/http_200", after + "responses/failed", applied + "foldport.summary_applied"} {
		if seen[key] != 1 {
			t.Errorf("got %d records for %s", seen[key], key)
		}
	}
}
