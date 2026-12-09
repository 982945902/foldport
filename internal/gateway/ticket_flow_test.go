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
	"strconv"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/tickets"
)

func TestTicketFlow(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Foldport-Ticket", "untrusted")
		if r.Header.Get("X-Test-Failure") == "1" {
			http.Error(w, "upstream-private-body", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: ready\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("upstream flush: %v", err)
		}
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
	  "plugins":[{"use":"proxy"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"expand"},{"use":"search"},{"use":"history","config":{"author":"model"}},{"use":"mcp"}],
	  "routes":{"POST /v1/responses":{"endpoint":"proxy"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	const session = "ticket-flow"
	groups, err := archive.OpenGroups(state, []string{"default"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := groups.Store("default")
	refs, seedErr := store.PutBatch(context.Background(), session, []archive.Original{{Kind: "tool", Text: "ab中def"}}, 0)
	closeErr := groups.Close()
	if seedErr != nil || closeErr != nil {
		t.Fatalf("seed archive: %v; close: %v", seedErr, closeErr)
	}
	server, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	request := func(method, path, owner, body string, failure bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		if owner != "" {
			r.Header.Set("X-Foldport-Session", owner)
		}
		if failure {
			r.Header.Set("X-Test-Failure", "1")
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		return w
	}
	mcp := func(method, params string) *httptest.ResponseRecorder {
		t.Helper()
		return request(http.MethodPost, "/mcp", session, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params), false)
	}
	if w := mcp("tools/list", `{}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"foldport_submit_ticket"`) ||
		!strings.Contains(w.Body.String(), `"name":"foldport_submit_request"`) {
		t.Fatalf("ticket tools missing: %d %s", w.Code, w.Body)
	}
	if w := mcp("tools/call", `{"name":"foldport_search","arguments":{"query":"\"/api/missing\""}}`); !strings.Contains(w.Body.String(), `"text":"[]"`) ||
		!strings.Contains(w.Body.String(), "No matching original or summary found in this conversation.") || strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("empty search must preserve the array and explain the miss: %s", w.Body)
	}
	if w := mcp("tools/call", `{"name":"foldport_submit_ticket","arguments":{"operation":"read cache","summary":"cache unavailable"}}`); !strings.Contains(w.Body.String(), `\"ticket_id\":`) || strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("manual ticket failed: %d %s", w.Code, w.Body)
	}
	const feature = `{"name":"foldport_submit_request","arguments":{"summary":"Show cache details","details":"I need to compare repeated requests."}}`
	for range 2 {
		if w := mcp("tools/call", feature); !strings.Contains(w.Body.String(), `\"ticket_id\":`) || strings.Contains(w.Body.String(), `"isError":true`) {
			t.Fatalf("session request failed: %d %s", w.Code, w.Body)
		}
	}
	if w := mcp("tools/call", `{"name":"foldport_submit_request","arguments":{"summary":"Empty details","details":"  "}}`); !strings.Contains(w.Body.String(), `"isError":true`) || strings.Contains(w.Body.String(), "Foldport ticket #") {
		t.Fatalf("invalid feature request was accepted or created an incident: %s", w.Body)
	}
	const badFold = `{"name":"compress","arguments":{"content":"m00001_aaaaaaaaaaaaaaaaaaaaaaaa–m00002_bbbbbbbbbbbbbbbbbbbbbbb\nprivate summary body"}}`
	for range 2 {
		w := mcp("tools/call", badFold)
		if !strings.Contains(w.Body.String(), `"isError":true`) || !strings.Contains(w.Body.String(), "invalid range header on line 1") ||
			!strings.Contains(w.Body.String(), `\"code\":\"invalid_compression_range\"`) || strings.Contains(w.Body.String(), "Foldport ticket #") {
			t.Fatalf("compression misuse did not return recovery without a ticket: %d %s", w.Code, w.Body)
		}
	}
	for _, tc := range []struct{ tool, ref, options, hint, action string }{
		{"foldport_expand", refs[0], "", "Use foldport_retrieve", "retry"},
		{"foldport_retrieve", "local://private-artifact.log", "", "Use read to open it", "retry"},
		{"foldport_retrieve", strings.ToUpper(refs[0]), "", "Copy the exact case-sensitive ref", "search_again"},
		{"foldport_retrieve", refs[0], `,"offset":3`, "copy next_offset verbatim", "restart_pagination"},
	} {
		args := fmt.Sprintf(`{"name":%q,"arguments":{"ref":%q%s}}`, tc.tool, tc.ref, tc.options)
		if w := mcp("tools/call", args); !strings.Contains(w.Body.String(), `"isError":true`) || !strings.Contains(w.Body.String(), tc.hint) ||
			!strings.Contains(w.Body.String(), `\"action\":\"`+tc.action+`\"`) || strings.Contains(w.Body.String(), "Foldport ticket #") {
			t.Fatalf("expected actionable %s receipt: %s", tc.tool, w.Body)
		}
	}
	page := mcp("tools/call", fmt.Sprintf(`{"name":"foldport_retrieve","arguments":{"ref":%q,"max_bytes":4}}`, refs[0]))
	var pageReceipt struct {
		Result struct{ Content []struct{ Text string } }
	}
	type pageResult struct {
		Text   string `json:"text"`
		Offset int    `json:"offset"`
		Next   int    `json:"next_offset"`
		Call   struct {
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"next_call"`
	}
	text := ""
	for index, want := range []struct {
		offset, next int
		text         string
	}{{0, 2, "ab"}, {2, 6, "中d"}, {6, 0, "ef"}} {
		var continuation pageResult
		if json.Unmarshal(page.Body.Bytes(), &pageReceipt) != nil || len(pageReceipt.Result.Content) != 1 ||
			json.Unmarshal([]byte(pageReceipt.Result.Content[0].Text), &continuation) != nil ||
			continuation.Offset != want.offset || continuation.Next != want.next || continuation.Text != want.text {
			t.Fatalf("page %d has incorrect UTF-8 range: %s", index, page.Body)
		}
		text += continuation.Text
		if want.next == 0 {
			if continuation.Call.Tool != "" || text != "ab中def" {
				t.Fatalf("incorrect terminal page: %s", page.Body)
			}
			break
		}
		if continuation.Call.Tool != "foldport_retrieve" {
			t.Fatalf("page %d has no continuation: %s", index, page.Body)
		}
		page = mcp("tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, continuation.Call.Tool, continuation.Call.Arguments))
	}
	archiveDB, err := sql.Open("sqlite3", filepath.Join(state, "groups", "default", "archive.sqlite")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer archiveDB.Close()
	if _, err := archiveDB.Exec(`DELETE FROM archive_entries WHERE session=? AND ref=?`, session, refs[0]); err != nil {
		t.Fatal(err)
	}
	readOriginal := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q}}}`, refs[0])
	if w := request(http.MethodPost, "/mcp", "other-session", readOriginal, false); strings.Contains(w.Body.String(), "Foldport ticket #") || !strings.Contains(w.Body.String(), "search_again") {
		t.Fatalf("different session got the issued-reference incident: %s", w.Body)
	}
	if w := request(http.MethodPost, "/mcp", session, readOriginal, false); !strings.Contains(w.Body.String(), "Foldport ticket #") || !strings.Contains(w.Body.String(), "use_ticket") {
		t.Fatalf("known missing original did not raise an incident: %s", w.Body)
	}
	failed := request(http.MethodPost, "/v1/responses", session, `{}`, true)
	httpID, err := strconv.ParseInt(failed.Header().Get("X-Foldport-Ticket"), 10, 64)
	if failed.Code != http.StatusBadGateway || err != nil || httpID <= 0 || !strings.Contains(failed.Body.String(), "upstream-private-body") {
		t.Fatalf("response failure lost its receipt or body: %d %v %s", failed.Code, failed.Header(), failed.Body)
	}
	if w := request(http.MethodPost, "/v1/responses", session, `{}`, false); w.Code != http.StatusOK || w.Body.String() != "data: ready\n\n" || !w.Flushed || w.Header().Get("X-Foldport-Ticket") != "" {
		t.Fatalf("stream changed: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := request(http.MethodPost, "/v1/responses", "", `{}`, true); w.Header().Get("X-Foldport-Ticket") != "" {
		t.Fatalf("stateless request received a ticket: %v", w.Header())
	}
	endpoint := "/_foldport/tickets"
	if w := request(http.MethodPost, endpoint, "", `{"summary":"Add graph export","details":"Export a compact CSV for comparisons."}`, false); w.Code != http.StatusOK {
		t.Fatalf("dashboard request failed: %d %s", w.Code, w.Body)
	}
	for _, test := range []struct {
		query string
		count int
	}{
		{"kind=request&status=open", 2},
		{"kind=all&status=open", 5},
	} {
		w := request(http.MethodGet, endpoint+"?"+test.query, "", "", false)
		var page tickets.Page
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Tickets) != test.count {
			t.Fatalf("unexpected list for %s: %d %s", test.query, w.Code, w.Body)
		}
		if got := page.Tickets[0]; got.Kind != tickets.RequestKind || got.Source != "dashboard" || got.Session != "" {
			t.Fatalf("unexpected dashboard request: %+v", got)
		}
		if test.query == "kind=request&status=open" {
			if got := page.Tickets[1]; got.Kind != tickets.RequestKind || got.Session != session || got.Count != 2 {
				t.Fatalf("unexpected session request: %+v", got)
			}
		}
	}
	w := request(http.MethodGet, endpoint+"?status=open&session="+session, "", "", false)
	var list tickets.Page
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Tickets) != 3 {
		t.Fatalf("want three session incidents: %d %s", w.Code, w.Body)
	}
	if list.ToolErrors != (tickets.ToolErrors{Failures: 6, Recovered: 3}) {
		t.Fatalf("unexpected same-session tool misuse metrics: %+v", list.ToolErrors)
	}
	if strings.Contains(w.Body.String(), "private summary body") || strings.Contains(w.Body.String(), "upstream-private-body") || strings.Contains(w.Body.String(), "private-artifact.log") {
		t.Fatal("ticket contains request or response body")
	}
	if got := list.Tickets[1]; got.Operation != "foldport_retrieve" || got.Summary != "Recently issued Foldport reference unavailable" || got.Session != session {
		t.Fatalf("unexpected genuine missing-reference ticket: %+v", got)
	}
	w = request(http.MethodPatch, fmt.Sprintf("%s/%d", endpoint, httpID), "", `{"status":"resolved","note":"Gateway recovered"}`, false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Gateway recovered") {
		t.Fatalf("ticket cannot be resolved: %d %s", w.Code, w.Body)
	}
	w = request(http.MethodGet, fmt.Sprintf("%s/%d", endpoint, httpID), "", "", false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"resolved"`) {
		t.Fatalf("ticket detail cannot be read: %d %s", w.Code, w.Body)
	}
}
