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
	"sync/atomic"
	"testing"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestToolOutputTrim(t *testing.T) {
	var modelCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = w.Write(body)
			return
		}
		modelCalls.Add(1)
		var request struct {
			Model    string
			Messages []struct{ Content string }
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "group/foldport-summary" || len(request.Messages) != 2 ||
			!strings.Contains(request.Messages[1].Content, "sshpass") || !strings.Contains(request.Messages[1].Content, "inner_precise=0") {
			t.Error("batch did not send both opaque remote outputs to the summary group")
		}
		if len(request.Messages) == 2 && strings.Contains(request.Messages[1].Content, "exact-limit progress") {
			t.Error("512-byte output reached the model")
		}
		decision := `{"results":[{"id":1,"kind":"build","keep":[[1,1]]},{"id":2,"kind":"build","keep":[[1,9999]]}]}`
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, decision)
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"default_provider":"test","default_profile":"test",
	  "providers":{"test":{"base_url":%q,"endpoints":{"relay":{"auth":"passthrough"},"chat":{"path":"/v1/chat/completions","auth":"none"}}}},
	  "models":{"trim":{"provider":"test","endpoint":"chat","model":"group/foldport-summary"}},"profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"mcp"},{"use":"tool_output_trim","config":{"model_ref":"trim"}},{"use":"jev"}],
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"jev.first_view"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *gateway.Server {
		t.Helper()
		srv, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	request := func(srv *gateway.Server, path, session, body string) (string, http.Header) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", session)
		r.Header.Set("X-Bili-Plugin", "omp")
		r.Header.Set("X-Bili-Plugin-Conversation", session)
		r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.String(), w.Header()
	}
	progress := strings.Repeat("verbose progress: compiling the same module again and again\r\n", 10)
	log := "build host=r1\r\nerror: missing target γ\r\n" + progress + "warning: target configuration differs\r\n" + progress + "exit code 2"
	schema := strings.Repeat("operator signature: inner_precise=0, dtype=bfloat16\n", 55)
	atLimit := strings.Repeat("exact-limit progress\n", 20)
	atLimit += strings.Repeat("x", 512-len(atLimit))
	args, _ := json.Marshal(map[string]string{"command": "sshpass -e ssh build-box 'python -' <<'PY'\nrun_build()\nPY"})
	body, err := json.Marshal(map[string]any{
		"biliJevHostSession": "owner", "tools": []any{map[string]string{"type": "function", "name": "foldport_retrieve"}},
		"input": []any{
			map[string]string{"role": "user", "content": "Why did the remote build fail?"},
			map[string]string{"type": "function_call", "call_id": "one", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call", "call_id": "two", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call", "call_id": "limit", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call_output", "call_id": "one", "output": log},
			map[string]string{"type": "function_call_output", "call_id": "two", "output": schema},
			map[string]string{"type": "function_call_output", "call_id": "limit", "output": atLimit},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := open()
	trimmed, headers := request(first, "/v1/responses", "owner", string(body))
	first.Close()
	var wire struct{ Input []struct{ Output string } }
	if err := json.Unmarshal([]byte(trimmed), &wire); err != nil || len(wire.Input) != 7 {
		t.Fatalf("invalid upstream request: %v", err)
	}
	view := wire.Input[4].Output
	ref := regexp.MustCompile(`fp_[A-Za-z0-9_-]{22}`).FindString(view)
	if ref == "" || headers.Get("X-Foldport-Jev-Refs") != "1" || strings.Contains(view, "verbose progress") ||
		!strings.Contains(view, "error: missing target γ\r\n") || !strings.Contains(view, "warning: target configuration differs\r\n") ||
		!strings.Contains(view, "source lines 3–12") || !strings.HasSuffix(view, "exit code 2") || wire.Input[5].Output != schema || wire.Input[6].Output != atLimit {
		t.Fatalf("unexpected trim or fallback: %s", view)
	}
	second := open()
	defer second.Close()
	replayed, _ := request(second, "/v1/responses", "owner", string(body))
	if replayed != trimmed || modelCalls.Load() != 1 {
		t.Fatalf("replay changed the wire view or called the model again; calls=%d", modelCalls.Load())
	}
	toolCall := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q,"max_bytes":8192}}}`, ref)
	retrieved, _ := request(second, "/mcp", "owner", toolCall)
	var receipt struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	var original struct{ Text string }
	if err := json.Unmarshal([]byte(retrieved), &receipt); err != nil || receipt.Result.IsError || len(receipt.Result.Content) != 1 ||
		json.Unmarshal([]byte(receipt.Result.Content[0].Text), &original) != nil || original.Text != log {
		t.Fatalf("original unavailable or changed: %s", retrieved)
	}
}
