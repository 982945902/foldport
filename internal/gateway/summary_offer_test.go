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
	"regexp"
	"strings"
	"testing"
	"time"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestSummaryOfferProtocol(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"history","config":{"author":"model","trigger_bytes":500,"keep_recent":1,"block_bytes":150}},{"use":"mcp"}],
	  "workflows":{"manual":{"nodes":[{"id":"fold","op":"history.project"}],"output":"fold"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"manual"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	request := func(path, session, body string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("X-Foldport-Session", session)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	mcp := func(session, method, params string) string {
		t.Helper()
		return request("/mcp", session, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params))
	}
	call := func(session, tool string, args any) (string, bool) {
		t.Helper()
		params, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		var receipt struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		response := mcp(session, "tools/call", string(params))
		if err := json.Unmarshal([]byte(response), &receipt); err != nil || len(receipt.Result.Content) != 1 {
			t.Fatalf("bad tool reply: %s", response)
		}
		return receipt.Result.Content[0].Text, receipt.Result.IsError
	}
	const older = `{"type":"function","name":"compress","description":"Foldport old compression"}`
	const newer = `{"type":"function","name":"foldport_submit_summary","description":"Foldport short offers"}`
	const summary = "The earlier investigation recorded the relevant evidence and the outstanding follow-up."
	body := func(tools, left, right string) string {
		return fmt.Sprintf(`{"tools":[%s],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":"protected boundary"},{"role":"assistant","content":%q},{"role":"user","content":"next"}]}`, tools, left, right)
	}
	oldLeft, oldRight := strings.Repeat("source left ", 90), strings.Repeat("source right ", 90)
	if catalog := mcp("old", "tools/list", `{}`); !strings.Contains(catalog, `"name":"compress"`) || !strings.Contains(catalog, `"name":"foldport_submit_summary"`) {
		t.Fatalf("expected both tool declarations: %s", catalog)
	}
	legacy := request("/v1/responses", "old", body(older, oldLeft, oldRight))
	spans := regexp.MustCompile(`m[0-9]{5,}_[0-9a-f]{24}–m[0-9]{5,}_[0-9a-f]{24}`).FindAllString(legacy, -1)
	if len(spans) != 2 || !strings.Contains(legacy, "Copy the full start and end refs") {
		t.Fatalf("legacy client lost the text offer: %v, received %.300s", spans, legacy)
	}
	if result, failed := call("old", "compress", map[string]string{"content": spans[0] + "\n" + summary}); failed || !strings.Contains(result, `"refs":["fp_`) {
		t.Fatalf("legacy submission failed: %s", result)
	}

	const session = "structured"
	const both = older + "," + newer
	input := body(both, oldLeft, oldRight)
	forwarded := request("/v1/responses", session, input)
	offerPattern := regexp.MustCompile(`(o_[A-Za-z0-9_-]{11}) \(items [0-9]+–[0-9]+, budget [1-9][0-9]* bytes\)`)
	ids := offerPattern.FindAllStringSubmatch(forwarded, -1)
	if len(ids) != 2 || strings.Contains(forwarded, `"name":"compress"`) || strings.Contains(forwarded, "Copy the full start and end refs") || !strings.Contains(forwarded, `"name":"foldport_submit_summary"`) {
		t.Fatalf("expected only the structured tool with two offered ranges: %v; tool or offer missing in %.260s", ids, forwarded)
	}
	id0, id1 := ids[0][1], ids[1][1]
	withoutTool := strings.TrimSuffix(body("", oldLeft, oldRight), "]}") + `,{"role":"assistant","content":"new work"},{"role":"user","content":"carry on"}]}`
	if quiet := request("/v1/responses", session, withoutTool); offerPattern.MatchString(quiet) {
		t.Fatal("request without a summary declaration unexpectedly issued offers")
	}
	type result struct {
		OfferID  string `json:"offer_id"`
		Ref      string `json:"ref"`
		Error    string `json:"error"`
		TicketID int64  `json:"ticket_id"`
		Code     string `json:"code"`
	}
	submit := func(owner string, ids ...string) []result {
		t.Helper()
		summaries := make([]map[string]string, len(ids))
		for i, id := range ids {
			summaries[i] = map[string]string{"offer_id": id, "summary": summary}
		}
		text, failed := call(owner, "foldport_submit_summary", map[string]any{"summaries": summaries})
		var receipt struct{ Results []result }
		if failed || json.Unmarshal([]byte(text), &receipt) != nil || len(receipt.Results) != len(ids) {
			t.Fatalf("bad structured receipt: %s", text)
		}
		return receipt.Results
	}
	if cross := submit("other", id0)[0]; cross.Ref != "" || cross.TicketID != 0 || cross.Code != "unknown_offer" || !strings.Contains(cross.Error, "no longer active") {
		t.Fatalf("cross-session offer accepted: %+v", cross)
	}
	tooLarge := map[string]any{"summaries": []map[string]string{{"offer_id": id0, "summary": strings.Repeat("内容", 3600)}}}
	if text, failed := call(session, "foldport_submit_summary", tooLarge); failed || !strings.Contains(text, "encoded fold is ") ||
		!strings.Contains(text, "maximum ") || !strings.Contains(text, "retry the same range") || strings.Contains(text, `"ref":`) {
		t.Fatalf("oversized offer should return the encoded size and limit: %s", text)
	}
	mixed := submit(session, "fp_not_an_offer", id0)
	if mixed[0].Error == "" || mixed[0].TicketID != 0 || mixed[0].Code != "invalid_id" || mixed[1].OfferID != id0 || !strings.HasPrefix(mixed[1].Ref, "fp_") || mixed[1].Error != "" {
		t.Fatalf("invalid item affected the valid summary: %+v", mixed)
	}
	// A fork changing only the later range leaves the earlier prefix valid.
	request("/v1/responses", session, body("", oldLeft, oldRight+"changed on the fork"))
	if stale := submit(session, id1)[0]; stale.Ref != "" || !strings.Contains(stale.Error, "no longer active for the current history") {
		t.Fatalf("changed branch accepted an old offer: %+v", stale)
	}
	if retry := submit(session, id0)[0]; retry.Ref != mixed[1].Ref || retry.Error != "" {
		t.Fatalf("non-idempotent retry: %+v", retry)
	}
	changed := map[string]any{"summaries": []map[string]string{{"offer_id": id0, "summary": summary + " Updated wording."}}}
	if text, failed := call(session, "foldport_submit_summary", changed); failed || !strings.Contains(text, "already summarized. Skip this ID") || !strings.Contains(text, `"status":"covered"`) || strings.Contains(text, `"ref":`) || strings.Contains(text, `"ticket_id":`) {
		t.Fatalf("covered offer should direct the caller to skip it: %s", text)
	}
	if text, failed := call(session, "foldport_retrieve", map[string]any{"ref": mixed[1].Ref, "max_bytes": 256}); failed || !strings.Contains(text, "source left") {
		t.Fatalf("structured receipt could not recover the source: %s", text)
	}
	projected := request("/v1/responses", session, input)
	if !strings.Contains(projected, summary) || strings.Contains(projected, oldLeft) || !strings.Contains(projected, "protected boundary") {
		t.Fatal("summary did not replay while preserving the user boundary")
	}
	request("/v1/responses", session, input)
	db, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	readMetrics := func() (promptstats.Snapshot, int, int) {
		t.Helper()
		var raw []byte
		var requests, total int
		if err := db.QueryRow(`SELECT requests,total_saved_tokens,snapshot FROM prompt_metrics WHERE session=?`, session).Scan(&requests, &total, &raw); err != nil {
			t.Fatal(err)
		}
		var s promptstats.Snapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		return s, requests, total
	}
	sample, requests, accumulated := readMetrics()
	var partsTotal int
	for _, tokens := range sample.Parts {
		partsTotal += tokens
	}
	if requests != 5 || sample.FoldTokens <= 0 || sample.SavedTokens != sample.FoldTokens || accumulated != 2*sample.SavedTokens ||
		sample.Parts["summaries"] <= 0 || sample.Parts["dialogue"] <= 0 || sample.SentTokens != partsTotal || sample.InputTokens <= sample.SentTokens {
		t.Fatalf("two forwarded folds were not attributed: %+v, requests=%d total=%d", sample, requests, accumulated)
	}
	cold := request("/v1/responses", session, body(both, "small", "small"))
	if strings.Contains(cold, `"name":"compress"`) || strings.Contains(cold, `"name":"foldport_submit_summary"`) {
		t.Fatal("compression tool was visible without offers")
	}
	sample, requests, total := readMetrics()
	if requests != 6 || sample.SavedTokens != 0 || sample.Parts["summaries"] != 0 || total != accumulated {
		t.Fatalf("archived but absent fold counted against the cold request: %+v, requests=%d total=%d", sample, requests, total)
	}
	if stale := submit(session, id1)[0]; stale.Ref != "" || !strings.Contains(stale.Error, "no longer active") {
		t.Fatalf("withdrawn offer accepted: %+v", stale)
	}

	const delayed = "delayed-structured-offer"
	delayedOffer := offerPattern.FindStringSubmatch(request("/v1/responses", delayed, input))
	if len(delayedOffer) == 0 {
		t.Fatal("missing candidate for delayed submission")
	}
	delayedID := delayedOffer[1]
	archiveDB, err := sql.Open("sqlite3", filepath.Join(state, "groups", "default", "archive.sqlite")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer archiveDB.Close()
	if _, err := archiveDB.Exec(`UPDATE history_fold_grants SET expires=? WHERE session=? AND id=?`, time.Now().Add(-90*time.Minute).UnixMicro(), delayed, delayedID); err != nil {
		t.Fatal(err)
	}
	if stale := submit(delayed, delayedID)[0]; stale.Ref != "" || !strings.Contains(stale.Error, "retry the same ID") {
		t.Fatalf("expired offer recovery guidance missing: %+v", stale)
	}
	if replay := request("/v1/responses", delayed, withoutTool); offerPattern.MatchString(replay) {
		t.Fatal("recovering the range should not require a new advertised offer")
	}
	if recovered := submit(delayed, delayedID)[0]; !strings.HasPrefix(recovered.Ref, "fp_") || recovered.Error != "" {
		t.Fatalf("same payload did not recover: %+v", recovered)
	}

	const missing = "missing-structured-offer"
	issued := offerPattern.FindStringSubmatch(request("/v1/responses", missing, input))
	if len(issued) != 2 {
		t.Fatal("missing candidate for the live-grant regression")
	}
	if _, err := archiveDB.Exec(`DELETE FROM history_fold_grants WHERE session=? AND id=?`, missing, issued[1]); err != nil {
		t.Fatal(err)
	}
	if got := submit(missing, issued[1])[0]; got.Code != "issued_offer_missing" || got.TicketID == 0 || got.Ref != "" {
		t.Fatalf("known live grant did not raise an incident: %+v", got)
	}

	// A subminimum candidate precedes more valid ranges than one call can carry.
	long := fmt.Appendf(nil, `{"tools":[%s],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q}`, newer, strings.Repeat("x", 50))
	for i := 0; i < 70; i++ {
		long = fmt.Appendf(long, `,{"role":"user","content":"boundary"},{"role":"assistant","content":%q}`, oldLeft)
	}
	long = append(long, `,{"role":"user","content":"next"}]}`...)
	const longSession = "wide-structured-batch"
	wide := request("/v1/responses", longSession, string(long))
	wideIDs := offerPattern.FindAllStringSubmatch(wide, -1)
	if len(wideIDs) != 64 || strings.Contains(wide, "(items 2–2,") {
		t.Fatalf("offered %d ranges; a single batch must fit the schema and skip unusable ranges", len(wideIDs))
	}
	batch := make([]string, len(wideIDs))
	for i, match := range wideIDs {
		batch[i] = match[1]
	}
	for _, r := range submit(longSession, batch...) {
		if !strings.HasPrefix(r.Ref, "fp_") || r.Error != "" {
			t.Fatalf("advertised batch could not be submitted: %+v", r)
		}
	}
}
