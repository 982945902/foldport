package gateway_test

import (
	"database/sql"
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
			!strings.Contains(request.Messages[1].Content, "sshpass") || !strings.Contains(request.Messages[1].Content, "inner_precise=0") ||
			!strings.Contains(request.Messages[1].Content, `"tool":"eval"`) {
			t.Error("batch did not send the eval build log and remote output to the summary group")
		}
		if len(request.Messages) == 2 && strings.Contains(request.Messages[1].Content, "exact-limit progress") {
			t.Error("512-byte output reached the model")
		}
		if len(request.Messages) == 2 && strings.Contains(request.Messages[1].Content, "upstream-original.log") {
			t.Error("an upstream excerpt reached the log classifier")
		}
		if len(request.Messages) == 2 && strings.Contains(request.Messages[1].Content, "mcp__browseros_neo_run") {
			t.Error("a BrowserOS receipt reached the log classifier")
		}
		if len(request.Messages) == 2 && (strings.Contains(request.Messages[1].Content, "exact source bytes") ||
			!strings.Contains(request.Messages[1].Content, "commit-level diff")) {
			t.Error("the classifier must receive commit diffs and skip Git file reads")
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
	js := "print(await sh('sshpass -e ssh build-box run_build'))\r\nprint('second line')\u2028print('third line')\n" + strings.Repeat("// parameters for the synthetic benchmark α\r\n", 80) + "print('finished')"
	jsAtLimit := strings.Repeat("x", 1024)
	jsSilent := "// " + strings.Repeat("configure probe; ", 80)
	jsMedia := "// " + strings.Repeat("prepare image; ", 80)
	jsLowGain := "//" + strings.Repeat("🐈", 257)
	const mediaOutput = `[{"type":"input_image","image_url":"data:image/png;base64,YQ=="}]`
	evalArgs := func(language, code string) string {
		args, err := json.Marshal(map[string]string{"language": language, "code": code, "title": "Synthetic build"})
		if err != nil {
			t.Fatal(err)
		}
		return string(args)
	}
	const browserTool = "mcp__browseros_neo_run"
	const browserArgs = `{"code":"return receipts"}`
	const shellBrowserArgs = `{"command":"mcp__browseros_neo_run 'return receipts'"}`
	const evalBrowserArgs = `{"language":"js","code":"print(await sh('mcp__browseros_neo_run ...'))"}`
	caption := strings.Repeat("Review the captured evidence before selecting the active page. ", 7)
	structured := fmt.Sprintf("\n```json\n{\n  \"logs\": [\"Warning: next observation is partial\"],\n  \"ok\": true,\n  \"session\": \"browser-session\",\n  \"output\": {\"id\":\"output-one\"},\n  \"value\": {\"ref\":\"e17\",\"summary\":%q}\n}\n```", caption)
	browserTail := "\n\n[browseros-neo session: browser-session]\n" + structured
	browserReceipt := fmt.Sprintf("ok\nreturn: {\n  \"summary\": %q,\n  \"ref\": \"e17\"\n}", caption) + browserTail
	shellBrowserReceipt := browserReceipt + "\n\n[took 2.29s]"
	evalBrowserReceipt := "browser receipt\n" + browserReceipt
	failedBrowserReceipt := strings.Replace(browserReceipt, `"ok": true`, `"ok": false`, 1)
	const sourceArgs = `{"command":"git --no-pager show --no-color 'HEAD:src/file with spaces.go' -- | nl -ba"}`
	const commitArgs = `{"command":"git show HEAD -- src/file.go"}`
	source := strings.Repeat("\tconst value = \"exact source bytes\"\r\n", 20)
	commitDiff := strings.Repeat("commit-level diff: +const previous = false\n", 20)
	incomplete := strings.Repeat("编译 🐈 progress\r\n", 60) + "\n[Full output: local://upstream-original.log (read it with offset/limit)]\n"
	incompleteParts, err := json.Marshal([]map[string]string{{"type": "input_text", "text": incomplete}})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"biliJevHostSession": "owner", "tools": []any{map[string]string{"type": "function", "name": "foldport_retrieve"}},
		"input": []any{
			map[string]string{"role": "user", "content": "Why did the remote build fail?"},
			map[string]string{"type": "function_call", "call_id": "one", "name": "eval", "arguments": evalArgs("js", js)},
			map[string]string{"type": "function_call", "call_id": "eval-limit", "name": "eval", "arguments": evalArgs("js", jsAtLimit)},
			map[string]string{"type": "function_call", "call_id": "eval-py", "name": "eval", "arguments": evalArgs("py", js)},
			map[string]string{"type": "function_call", "call_id": "eval-silent", "name": "eval", "arguments": evalArgs("js", jsSilent)},
			map[string]string{"type": "function_call", "call_id": "eval-media", "name": "eval", "arguments": evalArgs("js", jsMedia)},
			map[string]string{"type": "function_call", "call_id": "eval-low-gain", "name": "eval", "arguments": evalArgs("js", jsLowGain)},
			map[string]string{"type": "function_call", "call_id": "two", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call", "call_id": "limit", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call", "call_id": "browser", "name": browserTool, "arguments": browserArgs},
			map[string]string{"type": "function_call", "call_id": "shell-browser", "name": "bash", "arguments": shellBrowserArgs},
			map[string]string{"type": "function_call", "call_id": "eval-browser", "name": "eval", "arguments": evalBrowserArgs},
			map[string]string{"type": "function_call", "call_id": "failed-browser", "name": browserTool, "arguments": browserArgs},
			map[string]string{"type": "function_call", "call_id": "git-file", "name": "bash", "arguments": sourceArgs},
			map[string]string{"type": "function_call", "call_id": "git-commit", "name": "bash", "arguments": commitArgs},
			map[string]string{"type": "function_call", "call_id": "incomplete", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call", "call_id": "incomplete-parts", "name": "bash", "arguments": string(args)},
			map[string]string{"type": "function_call_output", "call_id": "one", "output": log},
			map[string]string{"type": "function_call_output", "call_id": "eval-limit", "output": "OK"},
			map[string]string{"type": "function_call_output", "call_id": "eval-py", "output": "OK"},
			map[string]string{"type": "function_call_output", "call_id": "eval-silent", "output": ""},
			map[string]any{"type": "function_call_output", "call_id": "eval-media", "output": json.RawMessage(mediaOutput)},
			map[string]string{"type": "function_call_output", "call_id": "eval-low-gain", "output": "OK"},
			map[string]string{"type": "function_call_output", "call_id": "two", "output": schema},
			map[string]string{"type": "function_call_output", "call_id": "limit", "output": atLimit},
			map[string]string{"type": "function_call_output", "call_id": "browser", "output": browserReceipt},
			map[string]string{"type": "function_call_output", "call_id": "shell-browser", "output": shellBrowserReceipt},
			map[string]string{"type": "function_call_output", "call_id": "eval-browser", "output": evalBrowserReceipt},
			map[string]string{"type": "function_call_output", "call_id": "failed-browser", "output": failedBrowserReceipt},
			map[string]string{"type": "function_call_output", "call_id": "git-file", "output": source},
			map[string]string{"type": "function_call_output", "call_id": "git-commit", "output": commitDiff},
			map[string]string{"type": "function_call_output", "call_id": "incomplete", "output": incomplete},
			map[string]any{"type": "function_call_output", "call_id": "incomplete-parts", "output": json.RawMessage(incompleteParts)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := open()
	trimmed, headers := request(first, "/v1/responses", "owner", string(body))
	first.Close()
	var wire struct {
		Input []struct {
			CallID    string `json:"call_id"`
			Output    json.RawMessage
			Arguments string
		}
	}
	if err := json.Unmarshal([]byte(trimmed), &wire); err != nil {
		t.Fatalf("invalid upstream request: %v", err)
	}
	outputs := make(map[string]string)
	scripts := make(map[string]string)
	for _, item := range wire.Input {
		if item.Output != nil {
			var text string
			if json.Unmarshal(item.Output, &text) != nil {
				text = string(item.Output)
			}
			outputs[item.CallID] = text
		}
		if item.Arguments != "" {
			scripts[item.CallID] = item.Arguments
		}
	}
	view := outputs["one"]
	refPattern := regexp.MustCompile(`fp_[A-Za-z0-9_-]{22}`)
	ref := refPattern.FindString(view)
	if ref == "" || headers.Get("X-Foldport-Jev-Refs") != "7" || strings.Contains(view, "verbose progress") ||
		!strings.Contains(view, "error: missing target γ\r\n") || !strings.Contains(view, "warning: target configuration differs\r\n") ||
		!strings.Contains(view, "source lines 3–12") || !strings.HasSuffix(view, "exit code 2") || outputs["two"] != schema || outputs["limit"] != atLimit {
		t.Fatalf("unexpected trim or fallback: %s", view)
	}
	if outputs["incomplete"] != incomplete || outputs["incomplete-parts"] != string(incompleteParts) {
		t.Fatal("upstream excerpts or their recovery instructions changed")
	}
	if outputs["git-file"] != source {
		t.Fatal("Git file read did not reach the upstream verbatim")
	}
	originals := map[string]string{ref: log}
	scriptRef := refPattern.FindString(scripts["one"])
	if scriptRef == "" || scriptRef == ref {
		t.Fatalf("complete eval has no separate script reference: %s", scripts["one"])
	}
	var scriptView struct{ Code, Language, Title string }
	if err := json.Unmarshal([]byte(scripts["one"]), &scriptView); err != nil || scriptView.Language != "js" ||
		scriptView.Title != "Synthetic build" || !strings.Contains(scriptView.Code, "run_build") || len(scriptView.Code) >= len(js)/2 ||
		scripts["eval-limit"] != evalArgs("js", jsAtLimit) || scripts["eval-py"] != evalArgs("py", js) {
		t.Fatal("script preview lost metadata, or shortened an unsupported input")
	}
	for _, line := range strings.FieldsFunc(scriptView.Code, func(r rune) bool {
		return r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029'
	}) {
		if !strings.HasPrefix(line, "// ") {
			t.Fatalf("historical script preview exposes executable source: %q", line)
		}
	}
	if !strings.Contains(scriptView.Code, "Historical preview only.") ||
		!strings.Contains(scriptView.Code, `// Source excerpt: "print(`) ||
		!strings.Contains(scriptView.Code, "print('second line') print('third line')") {
		t.Fatal("historical script preview lost its reuse guidance or quoted source excerpt")
	}
	originals[scriptRef] = js
	for id, original := range map[string]string{"eval-silent": jsSilent, "eval-media": jsMedia} {
		ref := refPattern.FindString(scripts[id])
		if ref == "" || len(scripts[id]) >= len(evalArgs("js", original)) {
			t.Fatalf("%s was not shortened independently of its result", id)
		}
		originals[ref] = original
	}
	if output, ok := outputs["eval-silent"]; !ok || output != "" || outputs["eval-media"] != mediaOutput || scripts["eval-low-gain"] != evalArgs("js", jsLowGain) {
		t.Fatal("non-text results or an argument with insufficient net savings changed")
	}
	for _, example := range []struct{ id, full, kept string }{
		{"browser", browserReceipt, "ok" + browserTail},
		{"shell-browser", shellBrowserReceipt, "ok" + browserTail + "\n\n[took 2.29s]"},
		{"eval-browser", evalBrowserReceipt, "browser receipt\nok" + browserTail},
	} {
		view := outputs[example.id]
		ref := refPattern.FindString(view)
		if ref == "" || strings.Contains(view, "\nreturn: ") || !strings.HasSuffix(view, example.kept) || len(view) >= len(example.full) {
			t.Fatalf("%s changed the structured result or kept the duplicate: %q", example.id, view)
		}
		originals[ref] = example.full
	}
	if outputs["failed-browser"] != failedBrowserReceipt {
		t.Fatal("an unsuccessful browser receipt was shortened")
	}
	second := open()
	defer second.Close()
	replayed, _ := request(second, "/v1/responses", "owner", string(body))
	if replayed != trimmed || modelCalls.Load() != 1 {
		t.Fatalf("replay changed the wire view or called the model again; calls=%d", modelCalls.Load())
	}
	type replayEnvelope struct{ Input []json.RawMessage }
	var original, prefix replayEnvelope
	if err := json.Unmarshal(body, &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(trimmed), &prefix); err != nil {
		t.Fatal(err)
	}
	more, err := json.Marshal(map[string]any{
		"biliJevHostSession": "owner", "tools": []any{map[string]string{"type": "function", "name": "foldport_retrieve"}},
		"input": append(original.Input, json.RawMessage(`{"role":"user","content":"What is the next step?"}`)),
	})
	if err != nil {
		t.Fatal(err)
	}
	forwarded, _ := request(second, "/v1/responses", "owner", string(more))
	var continued replayEnvelope
	if err := json.Unmarshal([]byte(forwarded), &continued); err != nil || len(continued.Input) != len(prefix.Input)+1 || modelCalls.Load() != 1 {
		t.Fatalf("unexpected continuation: %v", err)
	}
	for i, item := range prefix.Input {
		if string(item) != string(continued.Input[i]) {
			t.Fatalf("the continued prefix changed at item %d", i)
		}
	}
	for ref, expected := range originals {
		toolCall := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q,"max_bytes":8192}}}`, ref)
		retrieved, _ := request(second, "/mcp", "owner", toolCall)
		var receipt struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		var original struct {
			Text               string
			UpstreamIncomplete bool `json:"upstream_incomplete"`
		}
		if err := json.Unmarshal([]byte(retrieved), &receipt); err != nil || receipt.Result.IsError || len(receipt.Result.Content) != 1 ||
			json.Unmarshal([]byte(receipt.Result.Content[0].Text), &original) != nil || original.Text != expected || original.UpstreamIncomplete {
			t.Fatalf("original unavailable or changed: %s", retrieved)
		}
	}

	db, err := sql.Open("sqlite3", filepath.Join(state, "groups", "default", "archive.sqlite")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Seed excerpts written before Foldport learned to preserve upstream receipts.
	for _, legacy := range []struct{ ref, kind, text string }{
		{"fp_AAAAAAAAAAAAAAAAAAAAAA", "tool", incomplete},
		{"fp_BBBBBBBBBBBBBBBBBBBBBB", "tool_parts", string(incompleteParts)},
	} {
		if _, err := db.Exec(`INSERT INTO archive_entries(session,ref,kind,body) VALUES ('owner',?,?,?)`, legacy.ref, legacy.kind, legacy.text); err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for offset := 0; ; {
			args := fmt.Sprintf(`{"ref":%q,"offset":%d,"max_bytes":97}`, legacy.ref, offset)
			call := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":%s}}`, args)
			response, _ := request(second, "/mcp", "owner", call)
			var receipt struct {
				Result struct{ Content []struct{ Text string } }
			}
			var page struct {
				Ref                string
				Offset             int
				Text               string
				Total              int  `json:"total_bytes"`
				Next               int  `json:"next_offset"`
				UpstreamIncomplete bool `json:"upstream_incomplete"`
			}
			if json.Unmarshal([]byte(response), &receipt) != nil || len(receipt.Result.Content) != 1 ||
				json.Unmarshal([]byte(receipt.Result.Content[0].Text), &page) != nil || !page.UpstreamIncomplete ||
				page.Ref != legacy.ref || page.Offset != offset || page.Total != len(legacy.text) {
				t.Fatalf("lost upstream completeness or byte provenance: %s", response)
			}
			text.WriteString(page.Text)
			if page.Next == 0 {
				break
			}
			if page.Next <= offset || page.Next != text.Len() {
				t.Fatalf("invalid byte continuation %d at %d", page.Next, offset)
			}
			offset = page.Next
		}
		if text.String() != legacy.text {
			t.Fatal("pages failed to reconstruct the exact receipt and its recovery instructions")
		}
		batch := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve_batch","arguments":{"items":[{"ref":%q,"offset":%d,"max_bytes":97}]}}}`, legacy.ref, len(legacy.text))
		response, _ := request(second, "/mcp", "owner", batch)
		var receipt struct {
			Result struct{ Content []struct{ Text string } }
		}
		var result struct {
			Results []struct {
				Page struct {
					Text               string
					UpstreamIncomplete bool `json:"upstream_incomplete"`
				}
			}
		}
		if json.Unmarshal([]byte(response), &receipt) != nil || len(receipt.Result.Content) != 1 ||
			json.Unmarshal([]byte(receipt.Result.Content[0].Text), &result) != nil || len(result.Results) != 1 ||
			!result.Results[0].Page.UpstreamIncomplete || result.Results[0].Page.Text != "" {
			t.Fatalf("batch EOF lost upstream completeness: %s", response)
		}
	}
	var lowGainEntries int
	if err := db.QueryRow(`SELECT count(*) FROM archive_entries WHERE session=? AND kind='tool_call' AND body=?`, "owner", jsLowGain).Scan(&lowGainEntries); err != nil {
		t.Fatal(err)
	}
	if lowGainEntries != 0 {
		t.Fatal("eval script with insufficient net savings was archived")
	}

	// Expire only the archived original, leaving the committed view in place.
	updated, err := db.Exec(`UPDATE archive_entries SET expires=1 WHERE session=? AND ref IN (?,?)`, "owner", ref, scriptRef)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := updated.RowsAffected(); err != nil || n != 2 {
		t.Fatalf("expired %d originals, want 2: %v", n, err)
	}
	for run := range 2 {
		forwarded, headers := request(second, "/v1/responses", "owner", string(body))
		if err := json.Unmarshal([]byte(forwarded), &wire); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(forwarded, ref) || strings.Contains(forwarded, scriptRef) || headers.Get("X-Foldport-Jev-Refs") != "5" || modelCalls.Load() != 1 {
			t.Fatalf("replay %d kept an expired ref, changed other refs, or called the classifier again", run+1)
		}
		var restoredScript, restoredLog bool
		for _, item := range wire.Input {
			if item.CallID == "one" {
				restoredScript = restoredScript || item.Arguments == evalArgs("js", js)
				var text string
				_ = json.Unmarshal(item.Output, &text)
				restoredLog = restoredLog || text == log
			}
		}
		if !restoredScript || !restoredLog {
			t.Fatalf("replay %d did not restore the original eval script and output", run+1)
		}
	}
}
