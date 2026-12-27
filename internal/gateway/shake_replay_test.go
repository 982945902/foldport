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
)

func TestShakePreservesForwardedToolPointer(t *testing.T) {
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
	sessions := filepath.Join(state, "sessions")
	project := filepath.Join(sessions, "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},
	    {"use":"retrieve"},{"use":"mcp"},{"use":"jev","config":{"compact_json_history":true}},
	    {"use":"history","config":{"author":"model","token_trigger":true,"omp_snapshot":{"sessions_dir":%q}}}],
	  "workflows":{"chat":{"nodes":[{"id":"prepare","op":"jev.prepare"},
	    {"id":"history","op":"history.project","needs":["prepare"]},
	    {"id":"render","op":"jev.render","needs":["prepare","history"]}],"output":"render"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"chat"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL, sessions)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var records []string
	for i := range 200 {
		records = append(records, fmt.Sprintf(`{"id":%d,"name":"task-%d"}`, i, i))
	}
	original := "[" + strings.Join(records, ",") + "]"
	const args = `{"language":"js","code":"print(jobs)"}`
	const marker = "[shaken ~7100 tokens — recover: local://77.log (region 1)]"
	for _, tc := range []struct {
		name, owner, tip, lineage, output, arguments, flag string
		wantReplay bool
	}{
		{name: "descendant", tip: "shake", output: marker, wantReplay: true},
		{name: "unattested", tip: "previous", output: marker},
		{name: "sibling", tip: "sibling-shake", output: marker},
		{name: "fork-lineage", tip: "shake", lineage: "fork", output: marker},
		{name: "another-session", owner: "other", tip: "shake", output: marker},
		{name: "modified-marker", tip: "shake", output: marker + " changed"},
		{name: "changed-result", tip: "shake", output: "The build actually failed"},
		{name: "changed-arguments", tip: "shake", output: marker, arguments: `{"language":"js","code":"print(errors)"}`},
		{name: "changed-status", tip: "shake", output: marker, flag: `,"status":"failed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := tc.name
			delta := func(id, parent string) string {
				return fmt.Sprintf(`{"type":"custom","customType":"shake-delta-v1","id":%q,"parentId":%q,"data":{"ops":[{"kind":"toolResult","level":"elide","toolCallId":"abc|fc","entryId":"result","replacement":%q}]}}`+"\n", id, parent, marker)
			}
			journal := fmt.Sprintf(`{"type":"session","id":%q}
{"type":"message","id":"root"}
{"type":"message","id":"result","parentId":"root","message":{"role":"toolResult","toolCallId":"abc|fc","content":[{"type":"text","text":%q}]}}
{"type":"message","id":"previous","parentId":"result"}
`, owner, original)
			journal += delta("shake", "previous") + delta("sibling-shake", "result")
			if err := os.WriteFile(filepath.Join(project, "date_"+owner+".jsonl"), []byte(journal), 0600); err != nil {
				t.Fatal(err)
			}
			post := func(owner, tip, lineage, output, arguments, flag string) ([]byte, string) {
				t.Helper()
				body := fmt.Sprintf(`{"model":"test","biliJevHostSession":%q,"tools":[{"name":"foldport_retrieve","type":"function"}],"input":[{"role":"user","content":"list jobs"},{"type":"function_call","call_id":"abc","name":"eval","arguments":%q},{"type":"function_call_output","call_id":"abc","output":%q%s},{"role":"user","content":"next task"},{"type":"function_call","call_id":"tail","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"tail","output":%q}]}`, owner, arguments, output, flag, strings.Repeat("z", 22000))
				r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Bili-Plugin", "omp")
				r.Header.Set("X-Bili-Plugin-Conversation", owner)
				r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
				r.Header.Set("X-Foldport-Session", owner)
				r.Header.Set("X-Foldport-Omp-Tip", tip)
				r.Header.Set("X-Foldport-Omp-Lineage", lineage)
				r.Header.Set("X-Foldport-Request-Kind", "main")
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				var wire struct {
					Input []struct {
						Type, Output string
						CallID       string `json:"call_id"`
					}
				}
				if err := json.Unmarshal(w.Body.Bytes(), &wire); w.Code != http.StatusOK || err != nil {
					t.Fatalf("unexpected relay response %d: %v", w.Code, err)
				}
				for _, item := range wire.Input {
					if item.Type == "function_call_output" && item.CallID == "abc" {
						return w.Body.Bytes(), item.Output
					}
				}
				t.Fatal("relay omitted the original tool exchange")
				return nil, ""
			}
			firstWire, pointer := post(owner, "previous", "root", original, args, "")
			if !archive.IsToolPointer(pointer) {
				t.Fatalf("original did not produce a recoverable pointer: %.100s", pointer)
			}
			relayOwner, lineage, arguments := owner, "root", args
			if tc.owner != "" {
				relayOwner = tc.owner
			}
			if tc.lineage != "" {
				lineage = tc.lineage
			}
			if tc.arguments != "" {
				arguments = tc.arguments
			}
			wire, output := post(relayOwner, tc.tip, lineage, tc.output, arguments, tc.flag)
			if !tc.wantReplay {
				if output != tc.output {
					t.Fatalf("unexpected replacement: %.100s", output)
				}
				return
			}
			if !bytes.Equal(wire, firstWire) {
				t.Fatal("attested Shake changed the provider payload")
			}
			replayed, _ := post(owner, "shake", "root", marker, args, "")
			if !bytes.Equal(replayed, firstWire) {
				t.Fatal("subsequent replay changed the provider payload")
			}
			ref, _, _ := strings.Cut(strings.TrimPrefix(pointer, archive.ToolHeader), "]")
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q,"max_bytes":8192}}}`, ref)
			r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Foldport-Session", owner)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			var retrieved struct {
				Result struct {
					Content []struct{ Text string }
				}
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &retrieved) != nil || len(retrieved.Result.Content) == 0 {
				t.Fatalf("pointer retrieval failed: HTTP %d", w.Code)
			}
			var page archive.Page
			if err := json.Unmarshal([]byte(retrieved.Result.Content[0].Text), &page); err != nil || page.Text != original {
				t.Fatal("pointer did not recover the exact original")
			}
		})
	}
}
