package gateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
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

func TestFoldCachePrefixAcrossToolRoundsAndRestart(t *testing.T) {
	type wireRequest struct {
		Input []json.RawMessage
		Tools []json.RawMessage
	}
	captured := make(chan wireRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request wireRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		completed := 0
		for _, raw := range request.Input {
			var item struct{ Type string }
			if err := json.Unmarshal(raw, &item); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if item.Type == "function_call_output" {
				completed++
			}
		}
		select {
		case captured <- request:
		default:
			http.Error(w, "unexpected extra upstream request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		next := completed + 1
		fmt.Fprintf(w, `{"id":"resp_%d","object":"response","status":"completed","output":[{"type":"function_call","id":"fc_%d","call_id":"call_%d","name":"lookup","arguments":"{\"key\":%d}","status":"completed"}]}`, next, next, next, next)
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
	open := func() *gateway.Server {
		t.Helper()
		srv, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	srv := open()
	defer func() { srv.Close() }()
	post := func(path, body string) []byte {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("X-Foldport-Session", "fold-cache-prefix")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	const legacy = `{"type":"function","name":"compress","description":"Foldport history compression"}`
	const structured = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history summaries"}`
	const lookup = `{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"integer"}},"required":["key"]}}`
	const summary = "The earlier investigation recorded the initial lookup evidence and established the next action."
	source := strings.Repeat("initial lookup evidence; ", 70)
	input := `{"role":"developer", "content":"Use the lookup tool."},{"content":"Start the investigation.","role":"user"},` +
		fmt.Sprintf(`{"role":"assistant","content":%q}`, source) +
		`,{"role":"user","content":"Continue with the next lookup."}`
	forward := func(summaryTool string) (wireRequest, json.RawMessage) {
		t.Helper()
		body := post("/v1/responses", fmt.Sprintf(`{"model":"test-model","tools":[%s,%s],"input":[%s]}`, lookup, summaryTool, input))
		var response struct{ Output []json.RawMessage }
		if err := json.Unmarshal(body, &response); err != nil || len(response.Output) != 1 {
			t.Fatalf("unexpected Responses output: %s", body)
		}
		select {
		case request := <-captured:
			return request, response.Output[0]
		default:
			t.Fatal("request did not reach the Responses upstream")
			return wireRequest{}, nil
		}
	}

	// Seed the durable fold through the legacy submission API, then replay it
	// with the structured client tool declaration and the original history.
	seedRequest, _ := forward(legacy)
	seed := seedRequest.Input
	if len(seedRequest.Tools) != 2 || string(seedRequest.Tools[0]) != lookup || string(seedRequest.Tools[1]) != legacy {
		t.Fatalf("unexpected legacy tool declarations: %s", seedRequest.Tools)
	}
	if len(seed) != 5 || !bytes.Contains(seed[2], []byte(source)) {
		t.Fatalf("expected source and one appended fold offer: %s", seed)
	}
	span := regexp.MustCompile(`m[0-9]{5,}_[0-9a-f]{24}–m[0-9]{5,}_[0-9a-f]{24}`).FindString(string(seed[4]))
	if span == "" {
		t.Fatalf("missing fold offer: %s", seed[4])
	}
	var receipt struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	body := post("/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"compress","arguments":{"content":%q}}}`, span+"\n"+summary))
	if err := json.Unmarshal(body, &receipt); err != nil || receipt.Result.IsError || len(receipt.Result.Content) != 1 {
		t.Fatalf("legacy submission failed: %s", body)
	}
	var fold struct{ Refs []string }
	if err := json.Unmarshal([]byte(receipt.Result.Content[0].Text), &fold); err != nil || len(fold.Refs) != 1 || !strings.HasPrefix(fold.Refs[0], "fp_") {
		t.Fatalf("missing committed fold ref: %s", body)
	}

	sawOffer := false
	assertInput := func(phase string, request wireRequest, want []json.RawMessage) {
		t.Helper()
		got := request.Input
		// New offers can move or change as history grows. They appear only
		// after the stable conversation items on the wire.
		stable := len(want)
		hasOffer := len(got) == stable+1
		if hasOffer {
			var tail struct{ Role, Content string }
			if err := json.Unmarshal(got[stable], &tail); err != nil || tail.Role != "developer" || !strings.HasPrefix(tail.Content, "Use foldport_submit_summary to summarize consumed history.") {
				t.Fatalf("%s: unexpected trailing item: %s", phase, got[stable])
			}
		} else if len(got) != stable {
			t.Fatalf("%s: upstream input has %d items, want %d stable items and at most one offer note", phase, len(got), stable)
		}
		sawOffer = sawOffer || hasOffer
		wantTools := 1
		if hasOffer {
			wantTools = 2
		}
		if len(request.Tools) != wantTools || string(request.Tools[0]) != lookup || hasOffer && string(request.Tools[1]) != structured {
			t.Fatalf("%s: unexpected tool declarations with offer=%t: %s", phase, hasOffer, request.Tools)
		}
		for i, item := range want {
			if !bytes.Equal(got[i], item) {
				t.Fatalf("%s: input item %d changed\n got: %s\nwant: %s", phase, i, got[i], item)
			}
		}
	}
	folded, call := forward(structured)
	prefix := folded.Input
	if len(prefix) != 4 || !bytes.Contains(prefix[2], []byte(summary)) || !bytes.Contains(prefix[2], []byte(fold.Refs[0])) {
		t.Fatalf("committed fold did not replace its source in place: %s", prefix)
	}
	assertInput("folded input", folded, []json.RawMessage{seed[0], seed[1], prefix[2], seed[3]})

	for round := 1; round <= 3; round++ {
		if round == 3 {
			srv.Close()
			srv = open()
			replayed, next := forward(structured)
			assertInput("replay after restart", replayed, prefix)
			if !bytes.Equal(next, call) {
				t.Fatalf("replayed request returned %s, want %s", next, call)
			}
			call = next
		}
		// Preserve the upstream call as the client received it, followed by
		// a result with deliberately non-canonical JSON spacing and key order.
		result := json.RawMessage(fmt.Sprintf(`{"output":"value %d", "call_id":"call_%d","type":"function_call_output"}`, round, round))
		input += "," + string(call) + "," + string(result)
		want := append(prefix, call, result)
		items, next := forward(structured)
		assertInput(fmt.Sprintf("tool round %d", round), items, want)
		prefix, call = items.Input[:len(want)], next
	}
	if !sawOffer {
		t.Fatal("tool continuations never exercised the structured offer and declaration")
	}
}
