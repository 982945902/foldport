package gateway_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestPromptMetricsCompletedStreams(t *testing.T) {
	first := make(chan struct{})
	release := make(chan struct{})
	advance := make(chan struct{})
	terminalParts := []string{
		"event: response.com",
		"pleted\r\n",
		"da",
		`ta: {"response":{"id":"` + strings.Repeat("x", 256),
		`","usage":{"input_tokens":2345,` + "\r",
		"\n" + `data: "input_tokens_details":{"cached_tokens":0}}}}` + "\r\n\r",
		"\n",
	}
	deltaParts := []string{"event: response.output_text.delta\ndata: {}\n\n"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-Parent-Session") != "" || r.Header.Get("X-Foldport-Request-Kind") != "" ||
			r.Header.Get("X-Foldport-Omp-Tool-Sources") != "" || r.Header.Get("X-Foldport-Omp-Boundary-Type") != "" {
			t.Error("Foldport telemetry headers reached the upstream provider")
		}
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
		case "tagged side":
			fmt.Fprint(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":1800,"input_tokens_details":{"cached_tokens":600}}}}`+"\n\n")
			return
		case "failed":
			fmt.Fprint(w, "event: response.failed\r\ndata: {}\r\n\r\n")
			return
		case "fast":
			fmt.Fprint(w, "event: response.in_progress\n"+`data: {"delta":"`, strings.Repeat("x", 2<<20), `","response":{"usage":{"input_tokens":600}}}`+"\n\n")
			fmt.Fprint(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens_details":{"cached_tokens":42}}}}`+"\n\n")
			return
		case "terminal then cancel", "delta then cancel":
			parts := terminalParts
			if r.Header.Get("X-Test-Case") == "delta then cancel" {
				parts = deltaParts
			}
			for i, part := range parts {
				fmt.Fprint(w, part)
				w.(http.Flusher).Flush()
				if i+1 < len(parts) {
					select {
					case <-advance:
					case <-r.Context().Done():
						return
					}
				}
			}
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `data: {"type":"response.completed","response":{}}`+"\n\n")
	}))
	defer upstream.Close()
	state := t.TempDir()
	srv := openPromptMetricsGateway(t, state, upstream.URL)
	request := func(label string, stateless bool) int {
		body := fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"role":"user","content":"prompt text"}]}`, label)
		r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(body))
		r.Header.Set("X-Foldport-Session", "streams")
		r.Header.Set("X-Foldport-Omp-Tool-Sources", `{"read":"builtin"}`)
		if label == "fast" {
			r.Header.Set("X-Foldport-Omp-Tip", "tip")
			r.Header.Set("X-Foldport-Omp-Boundary", "boundary")
			r.Header.Set("X-Foldport-Omp-Boundary-Type", "compaction")
		}
		r.Header.Set("X-Test-Case", label)
		if stateless {
			r.Header.Set("X-Foldport-Stateless", "1")
		} else {
			r.Header.Set("X-Foldport-Request-Kind", "main")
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
	for _, label := range []string{"tagged side", "http error"} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(`{"model":"side","input":"test"}`))
		r.Header.Set("X-Foldport-Stateless", "1")
		r.Header.Set("X-Foldport-Parent-Session", "streams")
		r.Header.Set("X-Session-Id", "omp-side-recap-"+strings.Repeat("a", 48))
		r.Header.Set("X-Test-Case", label)
		srv.ServeHTTP(httptest.NewRecorder(), r)
	}
	db, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sides, err := promptstats.ReadSideMetrics(context.Background(), db, "streams")
	if err != nil || len(sides) != 1 || sides[0].Purpose != "recap" || sides[0].Requests != 2 ||
		sides[0].MeasuredRequests != 1 || sides[0].InputTokens != 1800 || sides[0].CachedTokens != 600 || sides[0].LatestAt.IsZero() {
		t.Fatalf("unexpected side metrics: %+v, %v", sides, err)
	}
	var requests, total int
	var firstAt, latestAt int64
	var raw []byte
	if err := db.QueryRow(`SELECT requests,total_saved_tokens,first_at,latest_at,snapshot FROM prompt_metrics WHERE session='streams'`).
		Scan(&requests, &total, &firstAt, &latestAt, &raw); err != nil {
		t.Fatal(err)
	}
	s := assertProviderUsage(t, raw, "", "42")
	line, err := promptstats.ReadTimeline(context.Background(), db, "default", "streams")
	if err != nil || len(line.Steps) != 2 || line.Steps[0].Model != "slow" || line.Steps[0].ProviderCachedTokens != nil ||
		line.Steps[1].Model != "fast" || line.Steps[1].ProviderCachedTokens == nil || *line.Steps[1].ProviderCachedTokens != 42 ||
		strings.Join(line.Steps[1].Events, ",") != "model,compact" {
		t.Fatalf("stream completion order, missing usage or side traffic polluted timeline: %+v %v", line, err)
	}
	if requests != 2 || total != 0 || s.Model != "fast" || s.RequestKind != "main" || firstAt >= latestAt || s.Parts["dialogue"] <= 0 {
		t.Fatalf("incorrect completion accounting: requests=%d total=%d first=%d latest=%d snapshot=%+v", requests, total, firstAt, latestAt, s)
	}

	finished := make(chan struct{}, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		srv.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	for label, parts := range map[string][]string{"terminal then cancel": terminalParts, "delta then cancel": deltaParts} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
		for i, part := range parts {
			got := make([]byte, len(part))
			if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != part {
				cancel()
				resp.Body.Close()
				t.Fatalf("%s fragment %d: got %q, want %q (%v)", label, i, got, part, err)
			}
			if i+1 < len(parts) {
				select {
				case advance <- struct{}{}:
				case <-ctx.Done():
					resp.Body.Close()
					t.Fatal(ctx.Err())
				}
			}
		}
		cancel()
		resp.Body.Close()
		<-finished
	}
	if err := db.QueryRow(`SELECT requests,snapshot FROM prompt_metrics WHERE session='closed-streams'`).Scan(&requests, &raw); err != nil {
		t.Fatal(err)
	}
	s = assertProviderUsage(t, raw, "2345", "0")
	if requests != 1 || s.Model != "terminal then cancel" {
		t.Fatalf("early close accounting: requests=%d snapshot=%+v", requests, s)
	}
}

func TestPromptMetricsProviderUsageJSON(t *testing.T) {
	cases := []struct {
		name, response, inputTokens, cachedTokens string
	}{
		{"reported", `{"id":"resp_1","usage":{"input_tokens":1050,"input_tokens_details":{"cached_tokens":0},"output_tokens":20}}`, "1050", "0"},
		{"missing", `{"id":"resp_2"}`, "", ""},
		{"input only", `{"usage":{"input_tokens":0}}`, "0", ""},
		{"negative input", `{"usage":{"input_tokens":-1,"input_tokens_details":{"cached_tokens":0}}}`, "", "0"},
		{"negative cached", `{"usage":{"input_tokens":0,"input_tokens_details":{"cached_tokens":-1}}}`, "0", ""},
		{"over capture limit", `{"output":"` + strings.Repeat("x", 2<<20) + `","usage":{"input_tokens":25}}`, "", ""},
	}
	responses := make(map[string]string, len(cases))
	for _, tc := range cases {
		responses[tc.name] = tc.response
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, responses[r.Header.Get("X-Test-Case")])
	}))
	defer upstream.Close()

	state := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE prompt_metrics (
		storage_group TEXT NOT NULL,
		session TEXT NOT NULL,
		first_at INTEGER NOT NULL,
		latest_at INTEGER NOT NULL,
		requests INTEGER NOT NULL,
		total_saved_tokens INTEGER NOT NULL,
		snapshot BLOB NOT NULL,
		PRIMARY KEY (storage_group, session)
	) WITHOUT ROWID;
	INSERT INTO prompt_metrics VALUES ('default', 'usage', 1, 1, 1, 4,
		'{"at":"1970-01-01T00:00:00.000000001Z","model":"legacy","inputTokens":12,"sentTokens":8,"savedTokens":4}');`); err != nil {
		t.Fatal(err)
	}
	srv := openPromptMetricsGateway(t, state, upstream.URL)
	readSnapshot := func(t *testing.T, wantRequests int) []byte {
		t.Helper()
		var requests, saved int
		var raw []byte
		if err := db.QueryRow(`SELECT requests,total_saved_tokens,snapshot FROM prompt_metrics WHERE storage_group='default' AND session='usage'`).Scan(&requests, &saved, &raw); err != nil {
			t.Fatal(err)
		}
		if requests != wantRequests || saved != 4 {
			t.Fatalf("got requests=%d saved=%d, want requests=%d saved=4", requests, saved, wantRequests)
		}
		return raw
	}
	legacy := assertProviderUsage(t, readSnapshot(t, 1), "", "")
	if legacy.Model != "legacy" || legacy.InputTokens != 12 || legacy.SentTokens != 8 || legacy.SavedTokens != 4 ||
		legacy.ProviderInputTokens != nil || legacy.ProviderCachedTokens != nil {
		t.Fatalf("legacy snapshot decoded incorrectly: %+v", legacy)
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(`{"model":"sample","input":"prompt text"}`))
			req.Header.Set("X-Foldport-Session", "usage")
			req.Header.Set("X-Test-Case", tc.name)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != tc.response {
				t.Fatalf("relay changed response: status=%d body bytes=%d want=%d", w.Code, w.Body.Len(), len(tc.response))
			}
			s := assertProviderUsage(t, readSnapshot(t, i+2), tc.inputTokens, tc.cachedTokens)
			if s.InputTokens != 4 || s.SentTokens != s.InputTokens || s.SavedTokens != 0 {
				t.Fatalf("existing prompt estimates changed: %+v", s)
			}
		})
	}
}

func openPromptMetricsGateway(t *testing.T, state, upstreamURL string) *gateway.Server {
	t.Helper()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}}],
	  "workflows":{"turn":{"nodes":[{"id":"capture","op":"archive.capture"}],"output":"capture"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"turn"}}
	}}}`, upstreamURL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

func assertProviderUsage(t *testing.T, raw []byte, input, cached string) promptstats.Snapshot {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["providerInputTokens"]) != input || string(fields["providerCachedTokens"]) != cached {
		t.Fatalf("provider usage got input=%q cached=%q, want input=%q cached=%q", fields["providerInputTokens"], fields["providerCachedTokens"], input, cached)
	}
	var s promptstats.Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}
