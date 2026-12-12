package gateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestToolCompressionWithoutModel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected auxiliary request to %s", r.URL.Path)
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
		"plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"mcp"},{"use":"jev","config":{"deduplicate_history":true}}],
		"routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"jev.first_view"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	post := func(srv *gateway.Server, path string, body []byte) ([]byte, http.Header) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", "owner")
		r.Header.Set("X-Bili-Plugin", "omp")
		r.Header.Set("X-Bili-Plugin-Conversation", "owner")
		r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes(), w.Header()
	}
	var search, log strings.Builder
	for i := range 140 {
		fmt.Fprintf(&search, "src/payments/%03d.go:45: func paymentStatus%03d() string {\n", i, i)
	}
	for i := range 70 {
		fmt.Fprintf(&log, "=== RUN   TestPayment/%d\n--- PASS: TestPayment/%d (0.01s)\n", i, i)
	}
	log.WriteString("PASS\nok\tpayments\t0.7s\n")
	var input []map[string]string
	add := func(id, name, args, output string) {
		input = append(input, map[string]string{"role": "user", "content": "Check " + id},
			map[string]string{"type": "function_call", "name": name, "arguments": args, "call_id": id},
			map[string]string{"type": "function_call_output", "call_id": id, "output": output})
	}
	for i := range 10 {
		add(fmt.Sprintf("search-%d", i), "grep", `{"pattern":"paymentStatus"}`, search.String())
	}
	add("runner", "bash", `{"command":"go test -v ./payments"}`, log.String())
	body, err := json.Marshal(map[string]any{"biliJevHostSession": "owner", "input": input,
		"tools": []map[string]string{{"type": "function", "name": "foldport_retrieve"}}})
	if err != nil {
		t.Fatal(err)
	}
	var first []byte
	for range 2 {
		srv, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		out, headers := post(srv, "/v1/responses", body)
		var projected struct{ Input []map[string]string }
		if err := json.Unmarshal(out, &projected); err != nil || len(projected.Input) != len(input) {
			t.Fatalf("invalid projection: %v", err)
		}
		if first != nil && !bytes.Equal(first, out) {
			t.Fatal("restarted server changed projection")
		}
		if first == nil {
			t.Logf("model-free prompt: %d -> %d bytes, %d -> %d estimated tokens", len(body), len(out), promptstats.Tokens(promptstats.Weight(body)), promptstats.Tokens(promptstats.Weight(out)))
			first = out
		}
		refs := make(map[string]string)
		count := 0
		for i, item := range projected.Input {
			if item["call_id"] != input[i]["call_id"] || item["arguments"] != input[i]["arguments"] || item["type"] != input[i]["type"] {
				t.Fatalf("changed pair at %d", i)
			}
			text := item["output"]
			if !archive.IsToolPointer(text) {
				if text != input[i]["output"] {
					t.Fatalf("unrecoverable change at %d", i)
				}
				continue
			}
			count++
			if item["call_id"] == "runner" && (!strings.Contains(text, "--- PASS: TestPayment/48 (0.01s)") || !strings.Contains(text, "ok\tpayments\t0.7s")) {
				t.Fatal("missing unique outcome or summary")
			}
			ref, _, _ := strings.Cut(strings.TrimPrefix(text, archive.ToolHeader), "]")
			refs[ref] = input[i]["output"]
		}
		if len(refs) != 2 || len(out) >= len(body)/2 || headers.Get("X-Foldport-Jev-Refs") != fmt.Sprint(count) {
			t.Fatalf("incomplete compression: %d refs, %d edits, headers %v", len(refs), count, headers)
		}
		for _, index := range []int{7, 8, 9} {
			if projected.Input[3*index+2]["output"] != search.String() {
				t.Fatal("protected tail or newest full result removed")
			}
		}
		for ref, expected := range refs {
			call := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q,"max_bytes":16384}}}`, ref)
			raw, _ := post(srv, "/mcp", []byte(call))
			var receipt struct {
				Result struct{ Content []struct{ Text string } }
			}
			var original struct{ Text string }
			if json.Unmarshal(raw, &receipt) != nil || len(receipt.Result.Content) != 1 || json.Unmarshal([]byte(receipt.Result.Content[0].Text), &original) != nil || original.Text != expected {
				t.Fatalf("archive did not return exact %s", ref)
			}
		}
		srv.Close()
	}
}
