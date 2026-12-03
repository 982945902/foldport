package gateway_test

import (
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

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestAdvisorHistoryBudgetAndIsolation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-History-Budget-Tokens") != "" {
			t.Error("private history budget reached the provider")
		}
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
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"expand"},
	    {"use":"history","config":{"author":"model","token_trigger":true,"keep_recent":1}},{"use":"mcp"}],
	  "workflows":{"turn":{"nodes":[{"id":"fold","op":"history.project"}],"output":"fold"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"turn"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	request := func(path, owner, body, budget string, native bool) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", owner)
		if native {
			r.Header.Set("X-Bili-Plugin", "omp")
			r.Header.Set("X-Bili-Plugin-Conversation", owner)
			r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		}
		r.Header.Set("X-Foldport-Context-Tokens", "1048576")
		if budget != "" {
			r.Header.Set("X-Foldport-History-Budget-Tokens", budget)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	const advisor = "omp-advisor-reviewer"
	const parent = "omp-parent"
	const sibling = "omp-advisor-sibling"
	const rebuilt = "omp-advisor-reviewer-next-generation"
	old := strings.Repeat("Prior evidence. ", 1400)
	recent := strings.Repeat("Current review details. ", 1300)
	body := func(owner string) string {
		return fmt.Sprintf(`{"biliJevHostSession":%q,"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport offers"}],"input":[{"role":"user","content":"Review the outstanding issue"},{"role":"assistant","content":%q},{"role":"user","content":%q}]}`, owner, old, recent)
	}
	offer := regexp.MustCompile(`(o_[A-Za-z0-9_-]{11}) \(items `)
	if raw := request("/v1/responses", parent, body(parent), "", true); offer.MatchString(raw) {
		t.Fatal("the same context unexpectedly crossed the main model's larger threshold")
	}
	if raw := request("/v1/responses", sibling, body(sibling), "10000", false); offer.MatchString(raw) {
		t.Fatal("a request without OMP ownership was allowed to set a history budget")
	}
	forwarded := request("/v1/responses", advisor, body(advisor), "10000", true)
	match := offer.FindStringSubmatch(forwarded)
	if len(match) == 0 {
		t.Fatalf("the Advisor budget failed to trigger a visible offer: %q", forwarded[max(0, len(forwarded)-900):])
	}
	const summary = "The earlier evidence identifies one unresolved issue that the next review must verify."
	submission := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_submit_summary","arguments":{"summaries":[{"offer_id":%q,"summary":%q}]}}}`, match[1], summary)
	type toolResponse struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	call := func(owner, body string) (string, bool) {
		t.Helper()
		raw := request("/mcp", owner, body, "", false)
		var result toolResponse
		if err := json.Unmarshal([]byte(raw), &result); err != nil || len(result.Result.Content) != 1 {
			t.Fatalf("invalid tool reply: %s", raw)
		}
		return result.Result.Content[0].Text, result.Result.IsError
	}
	for _, owner := range []string{parent, sibling, rebuilt} {
		if receipt, _ := call(owner, submission); !strings.Contains(receipt, "no longer active") {
			t.Fatalf("%s could use another Advisor's offer: %s", owner, receipt)
		}
	}
	receipt, failed := call(advisor, submission)
	ref := regexp.MustCompile(`"ref":"(fp_[A-Za-z0-9_-]{22})"`).FindStringSubmatch(receipt)
	if failed || len(ref) == 0 {
		t.Fatalf("the Advisor could not submit its own offer: %s", receipt)
	}
	replayed := request("/v1/responses", advisor, body(advisor), "10000", true)
	if !strings.Contains(replayed, summary) || !strings.Contains(replayed, recent) || strings.Contains(replayed, old) || len(replayed) >= len(body(advisor)) {
		t.Fatal("the next Advisor request did not replace only the old evidence with its summary")
	}
	expand := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"foldport_expand","arguments":{"ref":%q,"max_bytes":32768}}}`, ref[1])
	if original, failed := call(advisor, expand); failed || !strings.Contains(original, old) {
		t.Fatalf("the Advisor could not recover its own evidence: %.200s", original)
	}
	for _, owner := range []string{parent, sibling, rebuilt} {
		if original, failed := call(owner, expand); !failed {
			t.Fatalf("%s could read another Advisor's ref: %.200s", owner, original)
		}
	}
}
