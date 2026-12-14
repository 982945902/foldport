package gateway_test

import (
	"bytes"
	"crypto/sha256"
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

func TestOMPSummarySubmissionReplay(t *testing.T) {
	const owner = "omp-summary-session"
	const callID = "call_omp_summary"
	const topic = "Migration evidence"
	const summary = "The archived investigation established the evidence and the remaining handoff work."
	const tools = `[{"type":"function","name":"foldport_submit_summary","description":"[Foldport] Submit history summaries."}]`
	const start = `{"role":"user","content":[{"type":"input_text","text":"Investigate the migration"}]}`
	const recent = `{"role":"user","content":[{"type":"input_text","text":"Continue after the investigation"}]}`
	original := strings.Repeat("original migration evidence ", 80)
	old := fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q,"annotations":[]}],"status":"completed"}`, original)
	offer := regexp.MustCompile(`(o_[A-Za-z0-9_-]{11}) \(items `)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-Omp-Branch-Note") != "" {
			t.Error("internal branch-note identity leaked upstream")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if match := offer.FindSubmatch(body); len(match) != 0 {
			args := fmt.Sprintf(`{"summaries":[{"offer_id":%q,"summary":%q,"topic":%q}]}`, match[1], summary, topic)
			fmt.Fprintf(w, `{"id":"resp_offer","status":"completed","output":[{"type":"function_call","id":"fc_summary","call_id":%q,"name":"foldport_submit_summary","arguments":%q,"status":"completed"}]}`, callID, args)
			return
		}
		_, _ = w.Write(body)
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
	var noteProof string
	request := func(srv *gateway.Server, path, body string) []byte {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("X-Foldport-Session", owner)
		r.Header.Set("Content-Type", "application/json")
		if noteProof != "" {
			r.Header.Set("X-Bili-Plugin", "omp")
			r.Header.Set("X-Bili-Plugin-Conversation", owner)
			r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
			r.Header.Set("X-Foldport-Request-Kind", "main")
			r.Header.Set("X-Foldport-Omp-Tip", "tip")
			r.Header.Set("X-Foldport-Omp-Lineage", "root")
			r.Header.Set("X-Foldport-Omp-Memory", "v1 note-a constraint")
			r.Header.Set("X-Foldport-Omp-Branch-Note", noteProof)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	srv := open()
	defer func() { srv.Close() }()
	var initial struct {
		Output []struct {
			Arguments string
		}
	}
	response := request(srv, "/v1/responses", fmt.Sprintf(`{"tools":%s,"input":[%s,%s,%s]}`, tools, start, old, recent))
	if err := json.Unmarshal(response, &initial); err != nil || len(initial.Output) != 1 || !strings.Contains(initial.Output[0].Arguments, summary) {
		t.Fatalf("expected upstream summary call: %.240s, %v", response, err)
	}
	args := initial.Output[0].Arguments
	var receipt struct {
		Result struct {
			IsError bool
			Content []struct{ Type, Text string }
		}
	}
	response = request(srv, "/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"tools/call","params":{"name":"foldport_submit_summary","arguments":%s}}`, callID+"|fc_summary", args))
	if err := json.Unmarshal(response, &receipt); err != nil || receipt.Result.IsError || len(receipt.Result.Content) != 1 || receipt.Result.Content[0].Type != "text" || !strings.Contains(receipt.Result.Content[0].Text, `"ref":"fp_`) {
		t.Fatalf("expected actual successful MCP receipt: %s, %v", response, err)
	}

	// OMP's openai-responses serializer emits the complete journal, dropping
	// the provider item ID from the call and forwarding the MCP text as output.
	call := fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":"foldport_submit_summary","arguments":%q}`, callID, args)
	output := fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":%q}`, callID, receipt.Result.Content[0].Text)
	resend := fmt.Sprintf(`{"tools":%s,"input":[%s,%s,%s,%s,%s]}`, tools, start, old, recent, call, output)
	before := request(srv, "/v1/responses", resend)
	if n := bytes.Count(before, []byte(summary)); n != 1 || bytes.Contains(before, []byte(original)) {
		t.Errorf("full OMP resend exposed the summary %d times or preserved the folded source", n)
	}
	var forwarded struct{ Input []json.RawMessage }
	if err := json.Unmarshal(before, &forwarded); err != nil || len(forwarded.Input) != 5 {
		t.Fatalf("unexpected projected input: %.350s, %v", before, err)
	}
	if !bytes.Contains(forwarded.Input[3], []byte(`"call_id":"`+callID+`"`)) || !bytes.Contains(forwarded.Input[3], []byte(`"name":"foldport_submit_summary"`)) || string(forwarded.Input[4]) != output {
		t.Fatal("replay changed the receipt or broke Responses call/result adjacency")
	}
	srv.Close()
	srv = open()
	if after := request(srv, "/v1/responses", resend); !bytes.Equal(before, after) {
		t.Fatal("the complete projected request changed after reopening the same state")
	}
	const note = `{"role":"user","content":[{"type":"input_text","text":"[Foldport branch notes]\nchanged goal"}]}`
	noteProof = fmt.Sprintf("0:%x", sha256.Sum256([]byte(note)))
	marked := strings.Replace(resend, start, note+","+start, 1)
	native := strings.Replace(marked, `{`, `{"biliJevHostSession":"`+owner+`",`, 1)
	if got := request(srv, "/v1/responses", native); !bytes.Equal(got, bytes.Replace(before, []byte(start), []byte(note+","+start), 1)) {
		t.Fatalf("changed note disturbed the replay or receipt: %.360s", got)
	}
	for _, input := range []string{marked, strings.Replace(native, "changed goal", "user copy", 1), strings.Replace(native, "Investigate", "Fork", 1)} {
		if got := request(srv, "/v1/responses", input); !bytes.Contains(got, []byte(`"id":"resp_offer"`)) {
			t.Fatalf("unverified note or changed user history borrowed a summary: %.300s", got)
		}
	}
}
