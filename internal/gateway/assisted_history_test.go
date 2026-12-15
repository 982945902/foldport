package gateway_test

import (
	"bytes"
	"context"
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
	"time"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

// Exercise the shipped graph with isolated storage and a local-only provider.
// A blocked summary request must not hold up the primary model's tool round.
func TestMigratedAssistanceWithLiveToolRound(t *testing.T) {
	started := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if r.Header.Get("X-Foldport-Omp-Memory") != "" || r.Header.Get("X-Foldport-Omp-Learn") != "" {
			t.Error("private note signals reached the provider")
		}
		switch r.URL.Path {
		case "/v1/responses":
			w.Header().Set("X-Foldport-Omp-Candidates", "untrusted")
			_, _ = w.Write(body)
		case "/v1/chat/completions":
			started <- string(body)
			<-r.Context().Done()
		default:
			t.Errorf("unexpected provider endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "test.json")
	raw, err := os.ReadFile(filepath.Join("..", "..", "foldport.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["providers"] = map[string]any{"magpie": map[string]any{"base_url": upstream.URL, "endpoints": map[string]any{
		"relay": map[string]string{"auth": "passthrough"}, "chat": map[string]string{"auth": "none", "path": "/v1/chat/completions"},
		"system_one": map[string]string{"auth": "none", "path": "/v1/systemone"},
	}}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	owner, window := "script-owner", "48000"
	var memory string
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", owner)
		r.Header.Set("X-Foldport-Profile", "migrated")
		r.Header.Set("X-Bili-Plugin", "omp")
		r.Header.Set("X-Bili-Plugin-Conversation", owner)
		r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
		r.Header.Set("X-Foldport-Context-Tokens", window)
		if memory != "" {
			r.Header.Set("X-Foldport-Omp-Tip", "tip")
			r.Header.Set("X-Foldport-Request-Kind", "main")
			r.Header.Set("X-Foldport-Omp-Memory", memory)
			r.Header.Set("X-Foldport-Omp-Lineage", "root")
			r.Header.Set("X-Foldport-Omp-Learn", "v1")
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s returned %d: %.200s", path, w.Code, w.Body.String())
		}
		if w.Header().Get("X-Foldport-Omp-Candidates") != "" {
			t.Fatal("provider supplied an unverified memory receipt")
		}
		return w
	}
	tools := post("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if !strings.Contains(tools.Body.String(), "foldport_submit_summary") {
		t.Fatal("missing foreground submission tool")
	}
	const old = "earlier build report "
	prefix := fmt.Sprintf(`{"biliJevHostSession":"owner","tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"},{"type":"function","name":"foldport_retrieve"}],"input":[{"role":"user","content":"begin"},{"role":"assistant","content":%q},{"role":"user","content":%q},{"role":"assistant","content":"working"},{"role":"user","content":"continue active task"}`, strings.Repeat(old, 1200), strings.Repeat("protected tail ", 7200))
	// A pinned script can make the original wire look over budget. It must
	// neither count as pressure nor get sent back for a second compression.
	start, _, _ := strings.Cut(prefix, `,{"role":"assistant"`)
	args := fmt.Sprintf(`{"language":"js","code":%q}`, strings.Repeat("call();", 5400))
	script := strings.Replace(start, `"owner"`, `"script-owner"`, 1) + fmt.Sprintf(`,{"type":"function_call","name":"eval","arguments":%q,"call_id":"script"},{"type":"function_call_output","call_id":"script","output":"done"}`, args)
	initial := post("/v1/responses", script+`]}`)
	if !strings.Contains(initial.Body.String(), "Foldport archived eval script") {
		t.Fatal("script did not receive a recoverable view")
	}
	withTail := func(n int) string {
		return script + fmt.Sprintf(`,{"role":"assistant","content":%q},{"role":"user","content":%q},{"role":"assistant","content":"working"},{"role":"user","content":"active"}]}`, strings.Repeat(old, 1200), strings.Repeat("tail", n))
	}
	if low := post("/v1/responses", withTail(20000)); strings.Contains(low.Body.String(), "(items ") {
		t.Fatal("a projected script incorrectly triggered pressure")
	}
	if high := post("/v1/responses", withTail(27000)); !strings.Contains(high.Body.String(), "(items 4–4,") {
		t.Fatal("offer should contain only the remaining assistant text")
	}
	owner = "memory-owner"
	bound := strings.Replace(prefix, `"owner"`, `"memory-owner"`, 1) + `]}`
	ref, err := archive.OriginalRefs(context.Background(), owner)(archive.Original{Kind: "assistant", Text: strings.Repeat(old, 1200)})
	if err != nil {
		t.Fatal(err)
	}
	memory = "v1 note-a open:" + ref
	if out := post("/v1/responses", bound); strings.Contains(out.Body.String(), "(items ") || !strings.Contains(out.Body.String(), old) {
		t.Fatal("open evidence was offered for compression")
	}
	memory = "v1 note-b milestone:" + ref
	if out := post("/v1/responses", bound); !strings.Contains(out.Body.String(), "reviewed evidence in items 2–2") {
		t.Fatal("reviewed evidence was not identified in the offer")
	}
	memory = "v1 note-c constraint:" + ref
	if out := post("/v1/responses", bound); strings.Contains(out.Body.String(), "(items ") {
		t.Fatal("stale offer survived an active constraint")
	}
	memory = ""
	owner = "owner"
	first := post("/v1/responses", prefix+`]}`)
	if first.Header().Get("X-Foldport-Summary") != "" || !bytes.Contains(first.Body.Bytes(), []byte("(items ")) {
		t.Fatal("first request should only offer compression")
	}
	wire := prefix + `,{"type":"function_call","name":"lookup","call_id":"live","arguments":"{}"},{"type":"function_call_output","call_id":"live","output":"latest record"}]}`
	second := post("/v1/responses", wire)
	if second.Header().Get("X-Foldport-Summary") != "started" || !bytes.Contains(second.Body.Bytes(), []byte("latest record")) {
		t.Fatal("no assistance or missing current result")
	}
	select {
	case input := <-started:
		if !strings.Contains(input, old) || strings.Contains(input, "protected tail") || strings.Contains(input, "latest record") {
			t.Fatal("worker received history outside the prior offer")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing summary call")
	}
	retry := post("/v1/responses", wire)
	if retry.Header().Get("X-Foldport-Summary") != "" || !bytes.Equal(second.Body.Bytes(), retry.Body.Bytes()) {
		t.Fatal("retry forked a worker or changed evidence")
	}

	// The observed failure was repeated 1-of-64 commits. Stay below the
	// worker target so that only foreground receipts can move this prefix.
	owner, window = "batch-owner", "500000"
	var ranges strings.Builder
	for i := 0; i < 64; i++ {
		fmt.Fprintf(&ranges, `{"role":"user","content":"step %d"},{"role":"assistant","content":%q},`, i, fmt.Sprintf("result %d ", i)+strings.Repeat("text ", 1100))
	}
	batchWire := fmt.Sprintf(`{"biliJevHostSession":"batch-owner","tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"},{"type":"function","name":"foldport_retrieve"}],"input":[%s{"role":"user","content":%q},{"role":"assistant","content":"working"},{"role":"user","content":"active"}`, ranges.String(), strings.Repeat("tail", 6000))
	ids := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	original := post("/v1/responses", batchWire+`]}`).Body.String()
	batchIDs := ids.FindAllString(original, -1)
	if len(batchIDs) != 64 {
		t.Fatalf("got %d offers", len(batchIDs))
	}
	const evidence = "Confirmed the deployment order from the archived tool result for step "
	submit := func(i int) string {
		args := fmt.Sprintf(`{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"foldport_submit_summary","arguments":{"summaries":[{"offer_id":%q,"summary":"%s%d"}]}}}`, batchIDs[i], evidence, i)
		got := post("/mcp", args).Body.String()
		if !strings.Contains(got, `\"ref\":\"fp_`) {
			t.Fatalf("missing receipt: %.180s", got)
		}
		return got
	}
	for i := 0; i < 2; i++ {
		if submit(i) != submit(i) {
			t.Fatal("retry changed receipt")
		}
		batchWire += fmt.Sprintf(`,{"type":"function_call","name":"lookup","arguments":"{}","call_id":"r%d"},{"type":"function_call_output","call_id":"r%d","output":"ok"}`, i, i)
		out := post("/v1/responses", batchWire+`]}`).Body.String()
		if strings.Contains(out, evidence) || !strings.Contains(out, "result 0 ") || len(ids.FindAllString(out, -1)) != 64 || !strings.Contains(out, batchIDs[63]) {
			t.Fatal("small submission invalidated the stable prefix or reissued the batch")
		}
	}
	turn := batchWire + `,{"role":"user","content":"continue"}]}`
	out := post("/v1/responses", turn).Body.String()
	if strings.Count(out, evidence) != 2 || strings.Contains(out, "result 0 ") || !strings.Contains(out, "result 2 ") || ids.MatchString(out) {
		t.Fatal("expected one publication without a renewed offer")
	}
	grown := strings.Replace(turn, `"continue"`, fmt.Sprintf("%q", strings.Repeat("more ", 20000)), 1)
	out = post("/v1/responses", grown).Body.String()
	if !ids.MatchString(out) || strings.Contains(out, batchIDs[0]) || strings.Contains(out, batchIDs[1]) {
		t.Fatal("growth must offer only outstanding ranges")
	}
}
