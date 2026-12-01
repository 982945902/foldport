package gateway_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestPromptMetricsCompletedStreams(t *testing.T) {
	first := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Case") == "http error" {
			http.Error(w, "provider error", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		switch r.Header.Get("X-Test-Case") {
		case "slow":
			close(first)
			<-release
		case "missing completion":
			fmt.Fprint(w, `event: response.output_text.delta`+"\n"+`data: {"delta":"response.completed"}`+"\n\n")
			return
		case "failed":
			fmt.Fprint(w, "event: response.failed\r\ndata: {}\r\n\r\n")
			return
		case "terminal then cancel", "delta then cancel":
			event := "response.completed"
			if r.Header.Get("X-Test-Case") == "delta then cancel" {
				event = "response.output_text.delta"
			}
			fmt.Fprintf(w, "event: %s\ndata: {}\n\n", event)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `data: {"type":"response.completed","response":{}}`+"\n\n")
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}}],
	  "workflows":{"turn":{"nodes":[{"id":"capture","op":"archive.capture"}],"output":"capture"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"turn"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	request := func(label string, stateless bool) int {
		body := fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"role":"user","content":"prompt text"}]}`, label)
		r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(body))
		r.Header.Set("X-Foldport-Session", "streams")
		r.Header.Set("X-Test-Case", label)
		if stateless {
			r.Header.Set("X-Foldport-Stateless", "1")
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w.Code
	}
	done := make(chan int, 1)
	go func() { done <- request("slow", false) }()
	<-first
	fast := request("fast", false)
	close(release)
	if slow := <-done; slow != 200 || fast != 200 {
		t.Fatalf("stream failed: slow=%d fast=%d", slow, fast)
	}
	for _, label := range []string{"missing completion", "failed", "http error"} {
		request(label, false)
	}
	request("stateless", true)
	db, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests, total int
	var firstAt, latestAt int64
	var raw []byte
	if err := db.QueryRow(`SELECT requests,total_saved_tokens,first_at,latest_at,snapshot FROM prompt_metrics WHERE session='streams'`).
		Scan(&requests, &total, &firstAt, &latestAt, &raw); err != nil {
		t.Fatal(err)
	}
	var s promptstats.Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if requests != 2 || total != 0 || s.Model != "fast" || firstAt >= latestAt || s.Parts["dialogue"] <= 0 {
		t.Fatalf("incorrect completion accounting: requests=%d total=%d first=%d latest=%d snapshot=%+v", requests, total, firstAt, latestAt, s)
	}

	finished := make(chan struct{}, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		srv.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	for _, label := range []string{"terminal then cancel", "delta then cancel"} {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		body := fmt.Sprintf(`{"model":%q,"stream":true,"input":"prompt text"}`, label)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/v1/responses", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Foldport-Session", "closed-streams")
		req.Header.Set("X-Test-Case", label)
		resp, err := proxy.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		reader := bufio.NewReader(resp.Body)
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil || line == "\n" {
				err = readErr
				break
			}
		}
		cancel()
		resp.Body.Close()
		<-finished
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.QueryRow(`SELECT requests,snapshot FROM prompt_metrics WHERE session='closed-streams'`).Scan(&requests, &raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &s); err != nil || requests != 1 || s.Model != "terminal then cancel" {
		t.Fatalf("early close accounting: requests=%d snapshot=%+v err=%v", requests, s, err)
	}
}
