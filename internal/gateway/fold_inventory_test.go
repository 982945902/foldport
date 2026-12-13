package gateway_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestFoldInventoryMCP(t *testing.T) {
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := `{"upstream":"http://127.0.0.1:1","default_profile":"test","storage_groups":["work"],"profiles":{"test":{
		"plugins":[{"use":"archive","config":{"retention":"0s"}},{"use":"search"},{"use":"retrieve"},{"use":"expand"},{"use":"mcp"}],
		"routes":{"POST /mcp":{"endpoint":"mcp"}}
	}}}`
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	db, err := sql.Open("sqlite3", filepath.Join(state, "groups", "work", "archive.sqlite")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO archive_entries(session, ref, kind, body, expires) VALUES
		('current', 'fp_old', 'history_block', '[]', NULL),
		('current', 'b1', 'bili-summary', 'Original summary', NULL),
		('current', 'b1:metadata', 'bili-block-record', '{"topic":"导入主题"}', NULL),
		('current', 'b1:full', 'bili-reconstructed', 'Imported original', NULL),
		('current', 'b2', 'bili-summary', 'Expired summary', 1),
		('current', 'b2:full', 'bili-original', 'Expired original', 1),
		('current', 'fp_expired', 'history_block', '[]', 1),
		('current', 'b3', 'bili-summary', 'Summary remains available', NULL),
		('current', 'b3:metadata', 'bili-block-record', '{"topic":"Expired topic"}', 1),
		('current', 'b3:full', 'bili-original', 'Expired original', 1),
		('current', 'b4:full', 'bili-original', 'Orphan original', NULL),
		('current', 'b4:one', 'bili-original', 'Alternate orphan view', NULL),
		('current', 'fp_new', 'history_block', '[{"role":"assistant","content":"Native original"}]', NULL),
		('current', 'fp_tool', 'tool_output', 'Unrelated archive kind', NULL),
		('other', 'b1', 'bili-summary', 'Other session only', NULL),
		('other', 'b1:metadata', 'bili-block-record', '{"topic":"Other session topic"}', NULL);
	INSERT INTO history_summaries(session, ref, topic, summary, start_ref, end_ref) VALUES
		('current', 'fp_old', '', 'Legacy summary', 's1', 'e1'),
		('current', 'fp_expired', 'Expired native topic', 'Expired', 's2', 'e2'),
		('current', 'fp_new', 'Older placement', 'Superseded', 's3', 'e3'),
		('current', 'fp_new', 'Current native topic', 'Current', 's4', 'e4');
	WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n + 1 FROM seq WHERE n < 51)
	INSERT INTO archive_entries(session, ref, kind, body) SELECT 'many', 'b' || n, 'bili-summary', 'Summary' FROM seq`)

	rpc := func(session, method, params string) []byte {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", session)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned HTTP %d: %s", method, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	const inventory = "foldport_list_folds"
	var catalog struct {
		Result struct {
			Tools []struct {
				Name     string
				Approval string `json:"x-foldport-approval"`
			}
		}
	}
	listed := rpc("current", "tools/list", `{}`)
	if err := json.Unmarshal(listed, &catalog); err != nil || !slices.ContainsFunc(catalog.Result.Tools, func(tool struct {
		Name     string
		Approval string `json:"x-foldport-approval"`
	}) bool {
		return tool.Name == inventory && tool.Approval == "read"
	}) {
		t.Fatalf("inventory missing from read-only tool catalog: %s", listed)
	}
	call := func(session, tool, args string) (string, bool) {
		t.Helper()
		params := fmt.Sprintf(`{"name":%q,"arguments":%s}`, tool, args)
		body := rpc(session, "tools/call", params)
		var response struct {
			Error *struct{ Message string }
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(body, &response); err != nil {
			t.Fatalf("invalid tool response: %s", body)
		}
		if response.Error != nil {
			return response.Error.Message, true
		}
		if len(response.Result.Content) != 1 {
			t.Fatalf("invalid tool result: %s", body)
		}
		return response.Result.Content[0].Text, response.Result.IsError
	}
	page := func(session, args string) archive.FoldPage {
		t.Helper()
		text, failed := call(session, inventory, args)
		var value archive.FoldPage
		if failed || json.Unmarshal([]byte(text), &value) != nil || value.Folds == nil {
			t.Fatalf("invalid inventory page: %s", text)
		}
		return value
	}
	check := func(page archive.FoldPage, more bool, want ...archive.FoldRecord) {
		t.Helper()
		if !slices.Equal(page.Folds, want) || (page.NextCursor != "") != more {
			t.Fatalf("inventory page = %#v, want %#v (more=%v)", page, want, more)
		}
	}
	first := page("current", `{"limit":2}`)
	check(first, true,
		archive.FoldRecord{Ref: "fp_new", Source: "native", Topic: "Current native topic"},
		archive.FoldRecord{Ref: "b4:full", Source: "imported"})
	exec(`DELETE FROM archive_entries WHERE session = 'current' AND ref = 'b4:full';
	INSERT INTO archive_entries(session, ref, kind, body) VALUES ('current', 'b5', 'bili-summary', 'Added after first page')`)
	second := page("current", fmt.Sprintf(`{"limit":2,"cursor":%q}`, first.NextCursor))
	check(second, true,
		archive.FoldRecord{Ref: "b3", Source: "imported", Preview: "Summary remains available"},
		archive.FoldRecord{Ref: "b1", Source: "imported", Topic: "导入主题", OriginalRef: "b1:full"})
	check(page("current", fmt.Sprintf(`{"cursor":%q}`, second.NextCursor)), false,
		archive.FoldRecord{Ref: "fp_old", Source: "native", Preview: "Legacy summary"})
	check(page("other", fmt.Sprintf(`{"cursor":%q}`, second.NextCursor)), false)
	check(page("other", `{}`), false, archive.FoldRecord{Ref: "b1", Source: "imported", Topic: "Other session topic"})
	check(page("empty", `{}`), false)
	for _, tc := range []struct {
		args string
		size int
	}{{`{}`, 20}, {`{"limit":50}`, 50}} {
		p := page("many", tc.args)
		if len(p.Folds) != tc.size || p.NextCursor == "" {
			t.Fatalf("page with %s has %d folds and cursor %q", tc.args, len(p.Folds), p.NextCursor)
		}
	}
	for _, cursor := range []string{"0", "01", "-1", "bad", "9223372036854775808"} {
		text, failed := call("current", inventory, fmt.Sprintf(`{"cursor":%q,"limit":2}`, cursor))
		_, raw, _ := strings.Cut(text, "\n")
		var receipt struct {
			Code     string
			Recovery struct {
				Action, Tool string
				Arguments    json.RawMessage
			}
		}
		if !failed || json.Unmarshal([]byte(raw), &receipt) != nil || receipt.Code != "invalid_fold_cursor" ||
			receipt.Recovery.Action != "restart_pagination" || receipt.Recovery.Tool != inventory {
			t.Fatalf("expected a cursor correction without a service ticket for %q, got %s", cursor, text)
		}
		restarted := page("current", string(receipt.Recovery.Arguments))
		if len(restarted.Folds) != 2 || restarted.Folds[0].Ref != "b5" || restarted.NextCursor == "" {
			t.Fatalf("expected a fresh first page with the requested limit, got %+v", restarted)
		}
	}
	for _, args := range []string{`{"limit":0}`, `{"limit":51}`, `{"session":"other"}`} {
		if got, failed := call("current", inventory, args); !failed {
			t.Fatalf("accepted invalid inventory args %s: %s", args, got)
		}
	}
	if got, failed := call("", inventory, `{}`); !failed || !strings.Contains(got, "X-Foldport-Session") {
		t.Fatalf("unexpected stateless response: %s", got)
	}
	for _, tc := range []struct{ tool, ref, text string }{
		{"foldport_expand", first.Folds[0].Ref, "Native original"},
		{"foldport_retrieve", second.Folds[1].OriginalRef, "Imported original"},
	} {
		text, failed := call("current", tc.tool, fmt.Sprintf(`{"ref":%q}`, tc.ref))
		var entry archive.Page
		if failed || json.Unmarshal([]byte(text), &entry) != nil || !strings.Contains(entry.Text, tc.text) {
			t.Fatalf("could not recover listed original %q: %s", tc.ref, text)
		}
	}
}
