package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestSearchRerankCanary(t *testing.T) {
	var calls atomic.Int32
	var invalid atomic.Bool
	var stall atomic.Bool
	var stallNext atomic.Bool
	judge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model     string
			State     map[string]string
			Questions map[string]struct {
				Type         string
				Instructions map[string]string
			}
		}
		if r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer test-key" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "test-jev" || len(req.Questions) != 2 ||
			(req.State["original_question"] != "why trim" && req.State["original_question"] != "folding rationale") {
			t.Error("expected one batch with the query and two same-session passages")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if stall.Load() || stallNext.Swap(false) {
			<-r.Context().Done()
			return
		}
		answers := make(map[string]any, len(req.Questions))
		for id, q := range req.Questions {
			text := q.Instructions["passage"]
			if q.Type != "noul" || strings.Contains(text, "other-session") {
				t.Error("expected Noul and same-session evidence")
			}
			score := .1
			if strings.Contains(text, "retained the error lines") {
				score = .9
			}
			answers[id] = map[string]any{"type": "noul", "noul": score}
		}
		if invalid.Load() {
			answers["0"] = map[string]any{"type": "noul"}
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"answers": answers}); err != nil {
			t.Error(err)
		}
	}))
	defer judge.Close()

	state := t.TempDir()
	writeConfig := func(name, text string) string {
		t.Helper()
		path := filepath.Join(state, name)
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("FOLDPORT_TEST_JEV_KEY", "test-key")

	groups, err := archive.OpenGroups(state, []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := groups.Store("work")
	for _, session := range []string{"pilot", "control"} {
		_, err := store.PutBatch(context.Background(), session, []archive.Original{
			{Kind: "tool_output", Text: "why trim inner_precise"},
			{Kind: "assistant", Text: "The reason why we trim inner_precise is that it retained the error lines."},
			{Kind: "bili-summary", Text: "folding rationale"},
			{Kind: "bili-summary", Text: "folding rationale: retained the error lines"},
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.PutBatch(context.Background(), "unrelated", []archive.Original{{Kind: "tool_output", Text: "why trim other-session"}}, 0); err != nil {
		t.Fatal(err)
	}
	if err := groups.Close(); err != nil {
		t.Fatal(err)
	}

	profile := func(extra string) string {
		routes := ""
		if extra != "" {
			routes = `,"POST /_foldport/omp/memory-rank":{"endpoint":"recall.memory_rank"}`
		}
		return `{"plugins":[{"use":"archive","config":{"retention":"0s"}},{"use":"search"},{"use":"retrieve"},{"use":"mcp"}` + extra + `],"routes":{"POST /mcp":{"endpoint":"mcp"},"GET /search":{"endpoint":"archive.search"}` + routes + `}}`
	}
	config := writeConfig("foldport.json", fmt.Sprintf(`{"default_provider":"test","default_profile":"control","storage_groups":["work"],
		"providers":{"test":{"base_url":%q,"endpoints":{"relay":{"auth":"passthrough"},"system_one":{"path":"/v1/systemone","api_key_env":"FOLDPORT_TEST_JEV_KEY"}}}},
		"models":{"judge":{"provider":"test","endpoint":"system_one","model":"test-jev"}},"profiles":{"control":%s,"pilot":%s}}`,
		judge.URL, profile(""), profile(`,{"use":"search_rerank","config":{"model_ref":"judge"}}`)))
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	request := func(method, path, session, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", session)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d: %s", path, w.Code, w.Body)
		}
		return w
	}
	tool := func(session, name, query string, limit int) []archive.Hit {
		t.Helper()
		w := request(http.MethodPost, "/mcp", session, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"query":%q,"limit":%d}}}`, name, query, limit))
		var receipt struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		var hits []archive.Hit
		if json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Result.IsError || len(receipt.Result.Content) != 1 || json.Unmarshal([]byte(receipt.Result.Content[0].Text), &hits) != nil {
			t.Fatalf("invalid search response: %s", w.Body)
		}
		return hits
	}
	checkTop := func(hits []archive.Hit, want string) {
		t.Helper()
		if len(hits) != 1 || !strings.Contains(hits[0].Snippet, want) {
			t.Fatalf("expected one hit with %q, got %+v", want, hits)
		}
	}
	selectProfile := func(profile string) {
		request(http.MethodPost, "/_foldport/profiles", "", fmt.Sprintf(`{"session":"%x","profile":%q}`, sha256.Sum256([]byte("pilot")), profile))
	}

	before := tool("pilot", "foldport_search", "why trim", 1)
	checkTop(before, "why trim inner_precise")
	selectProfile("pilot")
	checkTop(tool("pilot", "foldport_search", "why trim", 1), "retained the error lines")
	checkTop(tool("control", "foldport_search", "why trim", 1), "why trim inner_precise")
	checkTop(tool("pilot", "foldport_search", "inner_precise", 1), "why trim inner_precise")
	if calls.Load() != 1 {
		t.Fatalf("only the eligible pilot search should call Jev, got %d calls", calls.Load())
	}

	contextHits := tool("pilot", "search_context", "folding rationale", 2)
	if len(contextHits) != 2 || !strings.Contains(contextHits[0].Snippet, "retained the error lines") {
		t.Fatalf("expected evidence first in search_context, got %+v", contextHits)
	}
	var httpHits []archive.Hit
	w := request(http.MethodGet, "/search?q=why+trim&limit=1", "pilot", "")
	if err := json.Unmarshal(w.Body.Bytes(), &httpHits); err != nil {
		t.Fatal(err)
	}
	checkTop(httpHits, "retained the error lines")

	invalid.Store(true)
	fallback := tool("pilot", "foldport_search", "why trim", 1)
	if !slices.Equal(fallback, before) {
		t.Fatalf("invalid scores changed lexical results: got %+v, want %+v", fallback, before)
	}
	stall.Store(true)
	if timedOut := tool("pilot", "foldport_search", "why trim", 1); !slices.Equal(timedOut, before) {
		t.Fatalf("scoring timeout changed lexical results: got %+v, want %+v", timedOut, before)
	}
	selectProfile("")
	if rolledBack := tool("pilot", "foldport_search", "why trim", 1); !slices.Equal(rolledBack, before) || calls.Load() != 5 {
		t.Fatalf("session rollback did not restore local search: hits %+v, calls %d", rolledBack, calls.Load())
	}

	stall.Store(false)
	invalid.Store(false)
	selectProfile("pilot")
	t.Setenv("FOLDPORT_TEST_JEV_KEY", "")
	checkTop(tool("pilot", "foldport_search", "why trim", 1), "retained the error lines")
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}
	if hits := tool("pilot", "foldport_search", "why trim", 1); !slices.Equal(hits, before) || calls.Load() != 6 {
		t.Fatalf("missing credentials should preserve local ranking without another request: hits %+v, calls %d", hits, calls.Load())
	}

	t.Run("context batch rerank budget and fallback", func(t *testing.T) {
		t.Setenv("FOLDPORT_TEST_JEV_KEY", "test-key")
		if err := srv.Reload(); err != nil {
			t.Fatal(err)
		}
		selectProfile("")
		local := tool("pilot", "search_context", "folding rationale", 2)
		selectProfile("pilot")
		start := calls.Load()
		stallNext.Store(true)
		w := request(http.MethodPost, "/mcp", "pilot", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_context_batch","arguments":{"items":[{"query":"folding rationale","limit":2},{"query":"folding rationale","limit":2},{"query":"folding rationale","limit":2}]}}}`)
		var receipt struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		var result struct {
			Results []struct{ Hits []archive.Hit }
		}
		if json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Result.IsError || len(receipt.Result.Content) != 1 ||
			json.Unmarshal([]byte(receipt.Result.Content[0].Text), &result) != nil || len(result.Results) != 3 {
			t.Fatalf("invalid batch response: %s", w.Body)
		}
		if calls.Load()-start != 2 || !slices.Equal(result.Results[0].Hits, local) ||
			!slices.Equal(result.Results[1].Hits, contextHits) || !slices.Equal(result.Results[2].Hits, local) {
			t.Fatalf("expected timeout fallback, scored hits, then budget fallback: %+v (%d calls)", result.Results, calls.Load()-start)
		}
	})

	t.Run("branch note scores distinguish rejection from an unavailable ranker", func(t *testing.T) {
		const path = "/_foldport/omp/memory-rank"
		const query = `{"query":"why trim","passages":["unrelated", "retained the error lines"]}`
		t.Setenv("FOLDPORT_TEST_JEV_KEY", "test-key")
		if err := srv.Reload(); err != nil {
			t.Fatal(err)
		}
		selectProfile("pilot")
		start := calls.Load()
		score := func(session, body, origin string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, strings.NewReader(body))
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Foldport-Session", session)
			r.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			return w
		}
		if score("control", query, "").Code != 404 || score("pilot", query, "http://localhost").Code != 403 ||
			score("pilot", `{"query":"why trim","passages":[`+strings.Repeat(`"a",`, 12)+`"b"]}`, "").Code != 400 || calls.Load() != start {
			t.Fatal("unmounted, cross-origin or over-budget input reached the scorer")
		}
		for body, want := range map[string]string{query: "[0.1,0.9]", strings.Replace(query, "retained the error lines", "noise", 1): "[0.1,0.1]"} {
			w := score("pilot", body, "")
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("wrong note scores: %d %s", w.Code, w.Body)
			}
		}
		invalid.Store(true)
		defer invalid.Store(false)
		if w := score("pilot", query, ""); w.Code != 204 || w.Body.Len() != 0 {
			t.Fatalf("partial scores must trigger local fallback: %d %s", w.Code, w.Body)
		}
	})
}
