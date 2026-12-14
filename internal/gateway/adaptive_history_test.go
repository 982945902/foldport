package gateway_test

import (
	"context"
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

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestAdaptiveHistory(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-Retrieval") != "" {
			t.Error("feedback leaked upstream")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	state := t.TempDir()
	const owner = "session-test"
	groups, err := archive.OpenGroups(state, []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := groups.Store("work")
	refs, err := store.PutBatch(context.Background(), owner, []archive.Original{
		{Kind: "tool", Text: "one"}, {Kind: "tool", Text: "two"}, {Kind: "tool", Text: "third original"},
		{Kind: "tool", Text: strings.Repeat("important proof ", 415)},
	}, 0)
	if closeErr := groups.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed archive: %v %v", err, closeErr)
	}
	const raw = `{"upstream":%q,"default_profile":"test","storage_groups":["work"],"profiles":{"test":{
		"plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"history","config":{"author":"model","token_trigger":true,"keep_recent":3,"replay_offer_notices":true}},
		{"use":"retrieve"},{"use":"expand"},{"use":"mcp"},{"use":"jev"}%s],
		"workflows":{"chat":{"nodes":[{"id":"prepare","op":"jev.prepare"},{"id":"capture","op":"archive.capture","needs":["prepare"]},{"id":"history","op":"history.project","needs":["capture"]},{"id":"render","op":"jev.render","needs":["history"]}],"output":"render"}},
		"routes":{"POST /mcp":{"endpoint":"mcp"},"POST /v1/responses":{"endpoint":"responses","workflow":"chat"}}}}}`
	path := filepath.Join(state, "config.json")
	configure := func(plugin string) {
		if err := os.WriteFile(path, fmt.Appendf(nil, raw, upstream.URL, plugin), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configure("")
	srv, err := gateway.Open(path, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	kind, lineage := "main", "root"
	post := func(route, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "http://localhost"+route, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", owner)
		r.Header.Set("X-Foldport-Request-Kind", kind)
		r.Header.Set("X-Foldport-Omp-Lineage", lineage)
		r.Header.Set("X-Foldport-Omp-Tip", "tip")
		r.Header.Set("X-Foldport-Context-Tokens", "100000")
		r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		r.Header.Set("X-Bili-Plugin", "omp")
		r.Header.Set("X-Bili-Plugin-Conversation", owner)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %.200s", route, w.Code, w.Body.String())
		}
		return w
	}
	tool := func(name, args string) string {
		t.Helper()
		w := post("/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
		var rpc struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &rpc) != nil || rpc.Result.IsError || len(rpc.Result.Content) == 0 {
			t.Fatalf("%s: %.240s", name, w.Body.String())
		}
		return rpc.Result.Content[0].Text
	}
	reads := func(which ...int) string {
		var b strings.Builder
		for i, index := range which {
			args := fmt.Sprintf(`{"ref":%q}`, refs[index])
			if index == 2 {
				args = fmt.Sprintf(`{"ref":%q,"offset":2,"max_bytes":5}`, refs[index])
			}
			fmt.Fprintf(&b, `,{"type":"function_call","name":"foldport_retrieve","arguments":%q,"call_id":"q%d"},{"type":"function_call_output","call_id":"q%d","output":%q}`, args, i, i, tool("foldport_retrieve", args))
		}
		return b.String()
	}
	old := strings.Repeat("cold evidence ", 1540) + "original: ORBIT-957"
	payload := func(receipts string, tail int) string {
		return fmt.Sprintf(`{"biliJevHostSession":%q,"tools":[{"type":"function","name":"foldport_retrieve"},{"type":"function","name":"foldport_expand"},{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":"begin"},{"role":"assistant","content":%q},{"role":"user","content":"investigate"}%s,{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"active"}]}`, owner, old, receipts, strings.Repeat("tail", tail))
	}
	const route = "/v1/responses"
	offer := regexp.MustCompile(`(o_[A-Za-z0-9_-]{11}) \(items `)
	input := payload(reads(0, 1, 2), 47000)
	baseline := post(route, input)
	if offer.Match(baseline.Body.Bytes()) || baseline.Header().Get("X-Foldport-Retrieval") != "" {
		t.Fatal("standard profile changed")
	}
	configure(`,{"use":"adaptive_history"}`)
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}
	kind = "advisor"
	if w := post(route, input); offer.Match(w.Body.Bytes()) || w.Header().Get("X-Foldport-Retrieval") != "" {
		t.Fatal("advisor changed the policy")
	}
	kind, lineage = "main", "sibling"
	if offer.Match(post(route, payload(reads(0, 1), 47000)).Body.Bytes()) {
		t.Fatal("sibling acquired a third read")
	}
	lineage = "root"
	w := post(route, input)
	var forwarded struct {
		Input []struct{ Role, Content string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &forwarded); err != nil || len(forwarded.Input) == 0 {
		t.Fatalf("invalid Responses input: %v", err)
	}
	last := forwarded.Input[len(forwarded.Input)-1]
	ids := offer.FindAllStringSubmatch(last.Content, -1)
	if last.Role != "developer" || len(ids) != 1 || w.Header().Get("X-Foldport-Retrieval") != "verified_reads" {
		t.Fatalf("expected earlier offer, got %v %v %.760s", ids, w.Header(), last.Content)
	}
	if retry := post(route, input); retry.Body.String() != w.Body.String() {
		t.Fatal("identical history changed on retry")
	}
	const summary = "Historical report retained for an exact audit. Read the original for its final identifier."
	result := tool("foldport_submit_summary", fmt.Sprintf(`{"summaries":[{"offer_id":%q,"summary":%q}]}`, ids[0][1], summary))
	var submitted struct{ Results []struct{ Ref string } }
	if json.Unmarshal([]byte(result), &submitted) != nil || len(submitted.Results) != 1 || submitted.Results[0].Ref == "" {
		t.Fatal(result)
	}
	next := post(route, input)
	if strings.Contains(next.Body.String(), "ORBIT-957") || !strings.Contains(next.Body.String(), summary) {
		t.Fatal("submitted fold did not replace the old report")
	}
	var page archive.Page
	original := tool("foldport_expand", fmt.Sprintf(`{"ref":%q,"max_bytes":65536}`, submitted.Results[0].Ref))
	if json.Unmarshal([]byte(original), &page) != nil || !strings.Contains(page.Text, old) || page.Next != 0 {
		t.Fatal("source was not fully recoverable")
	}
	t.Logf("first notice overhead %d bytes, replay saved %d bytes, original page %d bytes", w.Body.Len()-baseline.Body.Len(), baseline.Body.Len()-next.Body.Len(), page.Total)
	// Repeated recovery interrupts the early streak. Under normal pressure,
	// only the earlier copy is eligible, even alongside another cold block.
	repeated := strings.Replace(payload(reads(3, 3), 68000), "ORBIT-957", "other task", 1)
	repeat := post(route, repeated)
	if repeat.Header().Get("X-Foldport-Retrieval") != "repeated" || !strings.Contains(repeat.Body.String(), "items 2–2,") ||
		!strings.Contains(repeat.Body.String(), "items 4–5,") || strings.Contains(repeat.Body.String(), "–7,") {
		t.Fatalf("expected a protected second read under pressure: %.550s", repeat.Body.String()[max(0, repeat.Body.Len()-550):])
	}
}
