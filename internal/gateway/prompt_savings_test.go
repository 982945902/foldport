package gateway_test

import (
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

	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestPromptSavingsAttribution(t *testing.T) {
	slowReached := make(chan struct{})
	releaseSlow := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			decision := `{"results":[{"id":1,"kind":"build","keep":[[1,1]]}]}`
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, decision)
			return
		}
		if r.Header.Get("X-Foldport-Omp-Lineage") != "" {
			t.Error("OMP lineage reached the provider")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.Header.Get("X-Test-Mode") {
		case "json-fail":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"incomplete","usage":{"input_tokens":123}}`)
			return
		case "slow":
			close(slowReached)
			<-releaseSlow
		case "fail":
			fmt.Fprint(w, "event: response.failed\ndata: {}\n\n")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.Header.Get("X-Test-Mode") == "json-compatible" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", body)
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"default_provider":"test","default_profile":"test",
	  "providers":{"test":{"base_url":%q,"endpoints":{"relay":{"auth":"passthrough"},"chat":{"path":"/v1/chat/completions","auth":"none"}}}},
	  "models":{"trim":{"provider":"test","endpoint":"chat","model":"group/foldport-summary"}},"profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"expand"},{"use":"mcp"},
	    {"use":"history","config":{"trigger_bytes":200,"keep_recent":1,"block_bytes":200,"summary_bytes":1200}},
	    {"use":"tool_output_trim","config":{"model_ref":"trim"}},{"use":"jev"}],
	  "workflows":{"turn":{"nodes":[{"id":"prepare","op":"jev.prepare"},{"id":"fold","op":"history.project","needs":["prepare"]},
	    {"id":"render","op":"jev.render","needs":["prepare","fold"],"when":{"node":"prepare","field":"armed"}}],"output":"render"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"turn"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename)+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE prompt_metrics (
		storage_group TEXT NOT NULL, session TEXT NOT NULL, first_at INTEGER NOT NULL, latest_at INTEGER NOT NULL,
		requests INTEGER NOT NULL, total_saved_tokens INTEGER NOT NULL, snapshot BLOB NOT NULL,
		PRIMARY KEY (storage_group, session)
	) WITHOUT ROWID;
	INSERT INTO prompt_metrics VALUES ('default','owner',1,1,1,7,'{"model":"old"}');`); err != nil {
		t.Fatal(err)
	}
	open := func() *gateway.Server {
		t.Helper()
		srv, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		return srv
	}
	before := "Old decision " + strings.Repeat("with a detailed explanation ", 100)
	toolLog := "Build started.\n" + strings.Repeat("successful fixture compilation progress\n", 120)
	items := fmt.Sprintf(`[{"role":"user","content":%q},{"role":"assistant","content":"Accepted."},
		{"role":"user","content":"Compile the fixture."},{"type":"function_call","name":"shell","call_id":"tool-1","arguments":"{}"},
		{"type":"function_call_output","call_id":"tool-1","output":%q}`, before, toolLog)
	post := func(srv *gateway.Server, model, lineage, tip, mode, tail string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"model":%q,"stream":true,"biliJevHostSession":"owner","tools":[{"type":"function","name":"foldport_retrieve"}],"input":%s%s]}`, model, items, tail)
		r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", "owner")
		r.Header.Set("X-Bili-Plugin", "omp")
		r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		r.Header.Set("X-Bili-Plugin-Conversation", "owner")
		if lineage != "" {
			r.Header.Set("X-Foldport-Omp-Lineage", lineage)
		}
		r.Header.Set("X-Foldport-Omp-Tip", tip)
		r.Header.Set("X-Test-Mode", mode)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	assertProjected := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "[Foldport history fold: ") ||
			!strings.Contains(w.Body.String(), "[Foldport archived tool output: ") {
			t.Fatalf("expected both replacements on the wire, got HTTP %d, headers %v and body %q", w.Code, w.Header(), w.Body.String())
		}
	}
	read := func(wantRequests int, wantLegacy int64) promptstats.Snapshot {
		t.Helper()
		var requests int
		var legacy int64
		var raw []byte
		if err := db.QueryRow(`SELECT requests,total_saved_tokens,snapshot FROM prompt_metrics WHERE storage_group='default' AND session='owner'`).Scan(&requests, &legacy, &raw); err != nil {
			t.Fatal(err)
		}
		if requests != wantRequests || (wantLegacy >= 0 && legacy != wantLegacy) {
			t.Fatalf("requests=%d, legacy=%d, want %d and %d", requests, legacy, wantRequests, wantLegacy)
		}
		var sample promptstats.Snapshot
		if err := json.Unmarshal(raw, &sample); err != nil {
			t.Fatal(err)
		}
		return sample
	}
	assertCount := func(want int) {
		t.Helper()
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM prompt_replacement_seen WHERE storage_group='default' AND session='owner'`).Scan(&count); err != nil || count != want {
			t.Fatalf("seen count=%d, want %d, err=%v", count, want, err)
		}
	}
	assertSplit := func(split *promptstats.SavingsAttribution, first, replay int64) {
		t.Helper()
		if split == nil || split.FirstSavedTokens != first || split.ReplaySavedTokens != replay {
			t.Fatalf("attribution=%+v, want first=%d replay=%d", split, first, replay)
		}
	}

	srv := open()
	legacy := read(1, 7)
	if legacy.SavingsAttribution != nil || legacy.SavingsAttributionTotals != nil {
		t.Fatalf("old snapshot gained attribution: %+v", legacy)
	}
	if w := post(srv, "failed", "root", "tip-1", "fail", ""); !strings.Contains(w.Body.String(), "response.failed") {
		t.Fatalf("expected terminal failure, got HTTP %d: %q", w.Code, w.Body.String())
	}
	read(1, 7)
	assertCount(0)

	if _, err := db.Exec(`CREATE TRIGGER reject_prompt_sample BEFORE INSERT ON prompt_metrics
		BEGIN SELECT RAISE(ABORT,'fixture metrics error'); END`); err != nil {
		t.Fatal(err)
	}
	assertProjected(post(srv, "metrics-rollback", "root", "tip-1", "", ""))
	read(1, 7)
	assertCount(0)
	if _, err := db.Exec(`DROP TRIGGER reject_prompt_sample`); err != nil {
		t.Fatal(err)
	}

	assertProjected(post(srv, "first", "root", "tip-1", "", ""))
	first := read(2, -1)
	saved := int64(first.SavedTokens)
	if first.FoldTokens <= 0 || first.PointerTokens <= 0 {
		t.Fatalf("both replacements must save tokens: %+v", first)
	}
	read(2, 7+saved)
	assertSplit(first.SavingsAttribution, saved, 0)
	assertSplit(first.SavingsAttributionTotals, saved, 0)
	assertCount(2)
	rows, err := db.Query(`SELECT kind,length(fingerprint),original_weight,replacement_weight FROM prompt_replacement_seen WHERE session='owner' ORDER BY kind`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"history", "pointer"} {
		var kind string
		var digestBytes, original, replacement int
		if !rows.Next() {
			t.Fatalf("missing persisted %s replacement", want)
		}
		if err := rows.Scan(&kind, &digestBytes, &original, &replacement); err != nil || kind != want || digestBytes != 32 || original <= replacement || replacement <= 0 {
			t.Fatalf("persisted %s evidence: kind=%q digest=%d original=%d replacement=%d err=%v", want, kind, digestBytes, original, replacement, err)
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}

	assertProjected(post(srv, "repeat", "root", "tip-1", "", ""))
	assertSplit(read(3, 7+2*saved).SavingsAttribution, 0, saved)
	srv.Close()
	srv = open()
	const appended = `,{"role":"assistant","content":"Compile still running."}`
	assertProjected(post(srv, "append", "root", "tip-2", "", appended))
	assertSplit(read(4, 7+3*saved).SavingsAttribution, 0, saved)
	assertProjected(post(srv, "sibling", "fork", "tip-3", "", ""))
	assertSplit(read(5, 7+4*saved).SavingsAttribution, saved, 0)
	assertProjected(post(srv, "switched-back", "root", "tip-2", "", appended))
	assertSplit(read(6, 7+5*saved).SavingsAttribution, 0, saved)
	assertCount(4)

	assertProjected(post(srv, "older-client", "", "tip-old", "", ""))
	unknown := read(7, 7+6*saved)
	if unknown.SavingsAttribution != nil {
		t.Fatalf("latest sample lacked branch lineage: %+v", unknown.SavingsAttribution)
	}
	assertSplit(unknown.SavingsAttributionTotals, 2*saved, 3*saved)
	assertCount(4)

	const freshTail = `,{"type":"function_call","name":"shell","call_id":"tool-2","arguments":"{}"},{"type":"function_call_output","call_id":"tool-2","output":%q}`
	mixedTail := fmt.Sprintf(freshTail, toolLog+"repeat completed")
	assertProjected(post(srv, "mixed", "root", "tip-4", "", mixedTail))
	mixed := read(8, -1)
	newSaved := int64(mixed.SavedTokens) - saved
	if newSaved <= 0 || mixed.SavingsAttribution == nil || mixed.SavingsAttribution.FirstSavedTokens <= 0 || mixed.SavingsAttribution.ReplaySavedTokens <= 0 ||
		mixed.SavingsAttribution.FirstSavedTokens+mixed.SavingsAttribution.ReplaySavedTokens != int64(mixed.SavedTokens) {
		t.Fatalf("expected a split for the appended tool view: %+v", mixed)
	}
	assertCount(5)
	firstTotal := 2*saved + mixed.SavingsAttribution.FirstSavedTokens
	replayTotal := 3*saved + mixed.SavingsAttribution.ReplaySavedTokens

	slow := make(chan *httptest.ResponseRecorder, 1)
	go func() { slow <- post(srv, "slow", "concurrent", "tip-5", "slow", "") }()
	<-slowReached
	fast := post(srv, "fast", "concurrent", "tip-6", "", "")
	close(releaseSlow)
	assertProjected(fast)
	assertProjected(<-slow)
	latest := read(10, 7+9*saved+newSaved)
	if latest.Model != "fast" {
		t.Fatalf("stale request replaced the latest snapshot: %+v", latest)
	}
	assertSplit(latest.SavingsAttribution, saved, 0)
	assertSplit(latest.SavingsAttributionTotals, firstTotal+saved, replayTotal+saved)
	assertCount(7)

	// The prepared tool view is removed by the history projection on this fork.
	// Only the two folds on the final wire may consume first-send claims.
	const nextTurn = `,{"role":"user","content":"Next task."}`
	dropped := post(srv, "folded-tool", "folded-tool-fork", "tip-7", "", nextTurn)
	if dropped.Code != http.StatusOK || strings.Count(dropped.Body.String(), "[Foldport history fold: ") != 2 ||
		strings.Contains(dropped.Body.String(), "[Foldport archived tool output: ") {
		t.Fatalf("expected two folds and no tool view on the wire: %d %q", dropped.Code, dropped.Body.String())
	}
	projected := read(11, -1)
	assertSplit(projected.SavingsAttribution, int64(projected.FoldTokens), 0)
	assertCount(9)
	var leaked int
	if err := db.QueryRow(`SELECT count(*) FROM prompt_replacement_seen WHERE lineage='folded-tool-fork' AND kind='pointer'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("discarded pointer claimed attribution: count=%d err=%v", leaked, err)
	}

	short := func(model, owner string, wantRequests int) promptstats.Snapshot {
		t.Helper()
		body := fmt.Sprintf(`{"model":%q,"stream":true,"biliJevHostSession":%q,"input":"A short prompt."}`, model, owner)
		r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(body))
		r.Header.Set("X-Foldport-Session", "owner")
		r.Header.Set("X-Bili-Plugin", "omp")
		r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		r.Header.Set("X-Bili-Plugin-Conversation", "owner")
		r.Header.Set("X-Foldport-Omp-Lineage", "root")
		r.Header.Set("X-Foldport-Omp-Tip", "tip-8")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("short prompt failed: %d %q", w.Code, w.Body.String())
		}
		return read(wantRequests, -1)
	}
	zero := short("known-zero", "owner", 12)
	assertSplit(zero.SavingsAttribution, 0, 0)
	if unowned := short("unowned", "different-owner", 13); unowned.SavingsAttribution != nil {
		t.Fatalf("unowned lineage was accepted: %+v", unowned)
	}
	assertCount(9)

	if w := post(srv, "json-failed", "json-fork", "tip-9", "json-fail", ""); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"status":"incomplete"`) {
		t.Fatalf("expected a provider JSON failure in a 2xx response: %d %q", w.Code, w.Body.String())
	}
	jsonFailed := read(14, -1)
	if jsonFailed.SavingsAttribution != nil || jsonFailed.ProviderInputTokens == nil || *jsonFailed.ProviderInputTokens != 123 {
		t.Fatalf("JSON failure changed legacy usage accounting or consumed attribution: %+v", jsonFailed)
	}
	assertCount(9)
	assertProjected(post(srv, "json-fork-retry", "json-fork", "tip-9", "json-compatible", ""))
	assertSplit(read(15, -1).SavingsAttribution, saved, 0)
	assertCount(11)
}
