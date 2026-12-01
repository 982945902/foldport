package gateway_test

import (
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
	  "plugins":[{"use":"proxy"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"history","config":{"author":"model"}},{"use":"mcp"}],
	  "routes":{"POST /v1/responses":{"endpoint":"proxy"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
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
	const session = "ticket-flow"
	mcp := func(method, params string) *httptest.ResponseRecorder {
		t.Helper()
		return request(http.MethodPost, "/mcp", session, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params), false)
	}
	if w := mcp("tools/list", `{}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"foldport_submit_ticket"`) {
		t.Fatalf("ticket tool missing: %d %s", w.Code, w.Body)
	}
	if w := mcp("tools/call", `{"name":"foldport_submit_ticket","arguments":{"operation":"read cache","summary":"cache unavailable"}}`); !strings.Contains(w.Body.String(), `\"ticket_id\":`) || strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("manual ticket failed: %d %s", w.Code, w.Body)
	}
	const badFold = `{"name":"compress","arguments":{"content":"m00001_aaaaaaaaaaaaaaaaaaaaaaaa–m00002_bbbbbbbbbbbbbbbbbbbbbbb\nprivate summary body"}}`
	for range 2 {
		w := mcp("tools/call", badFold)
		if !strings.Contains(w.Body.String(), `"isError":true`) || !strings.Contains(w.Body.String(), "invalid range header on line 1") || !strings.Contains(w.Body.String(), "Foldport ticket #") {
			t.Fatalf("compression failure lost its receipt: %d %s", w.Code, w.Body)
		}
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
	w := request(http.MethodGet, endpoint+"?status=open&session="+session, "", "", false)
	var list struct {
		Tickets []tickets.Ticket `json:"tickets"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Tickets) != 3 {
		t.Fatalf("want three tickets: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "private summary body") || strings.Contains(w.Body.String(), "upstream-private-body") {
		t.Fatal("ticket contains request or response body")
	}
	if got := list.Tickets[1]; got.Operation != "compress" || got.Count != 2 || got.Session != session {
		t.Fatalf("unexpected grouped compression ticket: %+v", got)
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
