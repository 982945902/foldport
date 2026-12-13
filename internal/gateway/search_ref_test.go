package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestSearchByRef(t *testing.T) {
	const session = "ref-search"
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := `{"upstream":"http://127.0.0.1:1","default_profile":"test","storage_groups":["work"],"profiles":{"test":{
		"plugins":[{"use":"archive","config":{"retention":"0s"}},{"use":"search"},{"use":"retrieve"},{"use":"mcp"}],
		"routes":{"POST /mcp":{"endpoint":"mcp"},"POST /_foldport/omp/memory-evidence":{"endpoint":"recall.memory_evidence"}}
	}}}`
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	groups, err := archive.OpenGroups(state, []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := groups.Store("work")
	put := func(text string, ttl time.Duration) string {
		t.Helper()
		refs, err := store.PutBatch(context.Background(), session, []archive.Original{{Kind: "tool_output", Text: text}}, ttl)
		if err != nil {
			groups.Close()
			t.Fatal(err)
		}
		return refs[0]
	}
	const first = "Undefined Reference [foo::bar]"
	const second = "undefined reference [foo::bar]"
	prefix := "准备\n" + strings.Repeat("界", 24000) + "\nld: "
	ref := put(prefix+first+" from a.o\nld: "+second+" from b.o\n", 0)
	put("only in unrelated entry: "+second, 0)
	expired := put("expired output: "+second, time.Nanosecond)
	longPhrase := strings.Repeat("stage completed ", 40) + "ld: [foo::bar]"
	longRef := put("build log\n"+longPhrase+"\n", 0)
	frequentRef := put(strings.Repeat("diagnostic\n", 120), 0)
	const receipt = "FAIL Atlas 并发复测 42: expected AB, actual BA"
	proof, err := store.PutBatch(context.Background(), session, []archive.Original{
		{Kind: "history_block", Text: `[{"type":"function_call","arguments":"Atlas private arguments"},{"type":"function_call_output","output":[{"type":"input_text","text":"PASS Atlas 串行测试\n` + receipt + `"}]},{"role":"assistant","content":"Atlas 并发复测失败，出现乱序。"}]`},
		{Kind: "tool_parts", Text: `[{"type":"input_text","text":"unrelated"},{"type":"input_text","text":"Atlas confirmed"}]`},
		{Kind: "fold", Text: "Atlas summary only"},
		{Kind: "history_block", Text: `[{"type":"function_call","arguments":"Atlas private arguments"},{"role":"assistant","phase":"commentary","content":"Atlas commentary"}]`},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := store.PutBatch(context.Background(), "foreign", []archive.Original{{Kind: "tool_output", Text: "private evidence"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ limit, want int }{{-1, 10}, {0, 10}, {101, 100}} {
		actual, err := store.SearchRef(context.Background(), session, frequentRef, "diagnostic", tc.limit)
		if err != nil || len(actual) != tc.want {
			t.Errorf("store limit %d returned %d matches, want %d: %v", tc.limit, len(actual), tc.want, err)
		}
	}
	for _, query := range []string{"", " \t\n", `""`, `"   "`} {
		if _, err := store.SearchRef(context.Background(), session, frequentRef, query, 10); err == nil || !strings.Contains(err.Error(), "literal query must not be empty") {
			t.Errorf("store accepted blank literal query %q: %v", query, err)
		}
	}
	if err := groups.Close(); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	type result struct {
		IsError bool
		Content []struct{ Text string }
	}
	call := func(owner, tool, args string) result {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args)
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", owner)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var response struct{ Result result }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Result.Content) == 0 {
			t.Fatalf("%s returned HTTP %d: %s", tool, w.Code, w.Body)
		}
		return response.Result
	}
	search := func(owner, ref, query string, limit int) result {
		return call(owner, "foldport_search", fmt.Sprintf(`{"ref":%q,"query":%q,"limit":%d}`, ref, query, limit))
	}
	hitsOf := func(r result) []archive.RefHit {
		t.Helper()
		var hits []archive.RefHit
		if r.IsError || json.Unmarshal([]byte(r.Content[0].Text), &hits) != nil {
			t.Fatalf("unexpected search result: %+v", r)
		}
		return hits
	}
	hits := hitsOf(search(session, ref, `"`+second+`"`, 10))
	if len(hits) != 2 || hits[0].Ref != ref || hits[0].Kind != "tool_output" || hits[0].Line != 3 || hits[0].Offset != len(prefix) ||
		!strings.Contains(hits[0].Snippet, first+" from a.o") || hits[1].Line != 4 || hits[1].Offset != len(prefix+first+" from a.o\nld: ") {
		t.Fatalf("expected two source-ordered matches with original locations, got %+v", hits)
	}
	if limited := hitsOf(search(session, ref, second, 1)); !slices.Equal(limited, hits[:1]) {
		t.Fatalf("limit did not retain only the first match: %+v", limited)
	}
	if start := hitsOf(search(session, ref, "准备", 1)); len(start) != 1 || start[0].Line != 1 || start[0].Offset != 0 {
		t.Fatalf("expected UTF-8 match at start of original, got %+v", start)
	}
	pageResult := call(session, "foldport_retrieve", fmt.Sprintf(`{"ref":%q,"offset":%d,"max_bytes":64}`, ref, hits[0].Offset))
	var page archive.Page
	if pageResult.IsError || json.Unmarshal([]byte(pageResult.Content[0].Text), &page) != nil || !strings.HasPrefix(page.Text, first) {
		t.Fatalf("match offset did not locate the original bytes: %+v", pageResult)
	}
	miss := search(session, ref, "only in unrelated entry", 10)
	if miss.IsError || len(miss.Content) != 2 || miss.Content[0].Text != "[]" || miss.Content[1].Text != "No match found in the specified archive entry." {
		t.Fatalf("scoped miss should stay within the supplied ref: %+v", miss)
	}
	for _, query := range []string{longPhrase, `"` + longPhrase + `"`} {
		located := hitsOf(search(session, longRef, query, 2))
		if len(located) != 1 || located[0].Line != 2 || located[0].Offset != len("build log\n") {
			t.Fatalf("long literal did not locate the original: %+v", located)
		}
	}
	for _, tc := range []struct{ query, want string }{
		{`""`, "literal query must not be empty"},
		{strings.Repeat("界", 2731), "literal query must be at most 8192 bytes"},
	} {
		if r := search(session, longRef, tc.query, 2); !r.IsError || !strings.Contains(r.Content[0].Text, tc.want) {
			t.Fatalf("unexpected ref query result, wanted %q: %+v", tc.want, r)
		}
	}
	if r := call(session, "foldport_search", fmt.Sprintf(`{"query":%q}`, longPhrase)); !r.IsError || !strings.Contains(r.Content[0].Text, "query must have 1–32 terms") {
		t.Fatalf("conversation-search term limit was not enforced: %+v", r)
	}
	for _, tc := range []struct{ owner, ref, message string }{
		{"different-session", ref, "reference not found in this conversation"},
		{session, strings.ToUpper(ref), "reference not found in this conversation"},
		{session, expired, "reference not found in this conversation"},
		{session, "local://1.log", "OMP artifact URI"},
		{session, "/", "Omit ref"},
	} {
		if r := search(tc.owner, tc.ref, second, 10); !r.IsError || !strings.Contains(r.Content[0].Text, tc.message) {
			t.Fatalf("unexpected result for %s: %+v", tc.ref, r)
		}
	}

	t.Run("note citations use original lines only", func(t *testing.T) {
		query := func(owner, origin string, refs ...string) *httptest.ResponseRecorder {
			items := make([]string, len(refs))
			for i, id := range refs {
				items[i] = fmt.Sprintf(`{"ref":%q,"terms":["atlas","复测","foo::bar","private","expired"]}`, id)
			}
			body := `{"items":[` + strings.Join(items, ",") + `],"hints":["并发"]}`
			r := httptest.NewRequest(http.MethodPost, "http://localhost/_foldport/omp/memory-evidence", strings.NewReader(body))
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Foldport-Session", owner)
			r.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			return w
		}
		w := query(session, "", proof...)
		var lines []struct {
			Ref, Source, Text string
			Item, Part, Line  int
		}
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &lines) != nil || len(lines) != 2 ||
			lines[0].Ref != proof[0] || lines[0].Source != "tool" || lines[0].Item != 2 || lines[0].Part != 1 || lines[0].Line != 2 || lines[0].Text != receipt ||
			lines[1].Ref != proof[1] || lines[1].Part != 2 || lines[1].Text != "Atlas confirmed" {
			t.Fatalf("unexpected original locations: %d %s", w.Code, w.Body)
		}
		w = query(session, "", expired, foreign[0], ref)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lines) != nil || len(lines) != 1 || lines[0].Ref != ref || lines[0].Line != 3 || lines[0].Text != "ld: "+first+" from a.o" {
			t.Fatalf("missing references leaked or hid surviving evidence: %d %s", w.Code, w.Body)
		}
		if query(session, "http://localhost", ref).Code != 403 || query("", "", ref).Code != 400 ||
			query(session, "", "local://4").Code != 400 || query(session, "", ref, ref).Code != 400 ||
			query(session, "", append(proof, ref)...).Code != 400 {
			t.Fatal("accepted unscoped or invalid evidence request")
		}
	})

	t.Run("batch lookup budgets and isolation", func(t *testing.T) {
		type item struct {
			Hits      json.RawMessage
			Page      *archive.Page
			Truncated bool
			Error     string
			Code      string
			TicketID  int64 `json:"ticket_id"`
		}
		batch := func(tool, args string) []item {
			t.Helper()
			r := call(session, tool, args)
			var response struct{ Results []item }
			if r.IsError || json.Unmarshal([]byte(r.Content[0].Text), &response) != nil {
				t.Fatalf("unexpected %s response: %+v", tool, r)
			}
			return response.Results
		}
		found := batch("foldport_search_batch", fmt.Sprintf(`{"items":[{"ref":%q,"query":%q,"limit":1},{"ref":%q,"query":"private evidence"},{"query":"zznomatchzz"}]}`, ref, second, foreign[0]))
		var locations []archive.RefHit
		if len(found) != 3 || found[0].Error != "" || json.Unmarshal(found[0].Hits, &locations) != nil || !slices.Equal(locations, hits[:1]) ||
			!strings.Contains(found[1].Error, "reference not found in this conversation") || string(found[2].Hits) != "[]" || found[2].Truncated {
			t.Fatalf("expected source offsets, isolated foreign error, and a separate empty match: %+v", found)
		}
		paths := batch("foldport_search_batch", fmt.Sprintf(`{"items":[{"ref":"/","query":"diagnostic"},{"ref":%q,"query":%q,"limit":1},{"ref":"/Users/example/repo","query":"diagnostic"}]}`, ref, second))
		if len(paths) != 3 || string(paths[1].Hits) != string(found[0].Hits) || found[1].Code != "archive_ref_not_found" {
			t.Fatalf("path errors changed valid hits or missing-ref semantics: %+v", paths)
		}
		for _, result := range []item{paths[0], paths[2]} {
			if result.Code != "path_as_archive_ref" || !strings.Contains(result.Error, "Omit ref") || len(result.Hits) != 0 || result.TicketID != 0 {
				t.Fatalf("expected path correction without widening search: %+v", result)
			}
		}
		mixed := batch("foldport_search_batch", fmt.Sprintf(`{"items":[{"query":"diagnostic","limit":2},{"ref":%q,"query":%q,"limit":1},{"query":"zznomatchzz"},{"query":"   "}]}`, ref, second))
		var diagnostic []archive.Hit
		if len(mixed) != 4 || json.Unmarshal(mixed[0].Hits, &diagnostic) != nil || len(diagnostic) != 1 || diagnostic[0].Ref != frequentRef ||
			string(mixed[1].Hits) != string(found[0].Hits) || string(mixed[2].Hits) != "[]" || !strings.Contains(mixed[3].Error, "1–32 terms") {
			t.Fatalf("shared scan changed mixed query results: %+v", mixed)
		}
		bounded := batch("foldport_search_batch", fmt.Sprintf(`{"max_bytes":1024,"items":[{"ref":%q,"query":"diagnostic","limit":20},{"ref":%q,"query":%q,"limit":1}]}`, frequentRef, ref, second))
		if len(bounded) != 2 || !bounded[0].Truncated || bounded[1].Truncated || len(bounded[0].Hits)+len(bounded[1].Hits) > 1024 || string(bounded[1].Hits) == "[]" {
			t.Fatalf("expected bounded hits with room for both queries: %+v", bounded)
		}
		pages := batch("foldport_retrieve_batch", fmt.Sprintf(`{"max_bytes":1024,"items":[{"ref":%q,"offset":%d},{"ref":%q},{"ref":%q,"offset":1},{"ref":%q,"offset":%d,"max_bytes":64}]}`,
			ref, len("准备\n"), foreign[0], ref, ref, hits[0].Offset))
		if len(pages) != 4 || pages[0].Page == nil || pages[3].Page == nil ||
			pages[1].Code != "archive_ref_not_found" || pages[1].TicketID != 0 || pages[2].Code != "invalid_page_range" || pages[2].TicketID != 0 {
			t.Fatalf("expected working pages alongside isolated item errors: %+v", pages)
		}
		p, match := pages[0].Page, pages[3].Page
		if !utf8.ValidString(p.Text) || p.Next <= p.Offset || p.Next != p.Offset+len(p.Text) || len(p.Text)+len(match.Text) > 1024 || match.Text != page.Text {
			t.Fatalf("expected UTF-8 cursor before the next byte and unchanged match excerpt: %+v, %+v", p, match)
		}
		follow := batch("foldport_retrieve_batch", fmt.Sprintf(`{"items":[{"ref":%q,"offset":%d,"max_bytes":64}]}`, ref, p.Next))
		if len(follow) != 1 || follow[0].Page == nil || follow[0].Page.Offset != p.Next || follow[0].Page.Text != strings.Repeat("界", 21) {
			t.Fatalf("batch cursor did not resume on the next complete rune: %+v", follow)
		}
		tooMany := `{"items":[` + strings.Repeat(`{"query":"diagnostic"},`, 8) + `{"query":"diagnostic"}]}`
		if result := call(session, "foldport_search_batch", tooMany); !result.IsError {
			t.Fatal("accepted a batch of more than eight queries")
		}
	})
}
