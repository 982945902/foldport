package responses

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"foldport/internal/promptstats"
)

func TestContextItems(t *testing.T) {
	body := []byte(`{"model":"one","instructions":"private <skills>\n- catalog: Private\n<skill name=\"custom\">Use this</skill>\n</skills>","tools":[{"name":"read","description":"private schema"}],"input":[{"role":"developer","content":[{"text":"<skills>\n- embedded: A\n</skills>"}]},{"role":"user","content":"[IMPORTANT: User invoked the \"chosen\" skill; follow its instructions. Full skill below.]\nABC\nUser: private"},{"type":"function_call","name":"read","call_id":"r","arguments":"{\"path\":\"skill://build/SKILL.md\"}"},{"type":"function_call_output","call_id":"r","output":"private result"},{"type":"function_call","name":"search_context_batch","call_id":"s"},{"type":"tool_search_output","tools":[{"type":"function","name":"weather"}]},{"type":"reasoning","encrypted_content":"never-store"}]}`)
	headers := http.Header{}
	headers.Set("X-Foldport-Omp-Tool-Sources", `{"weather":"MCP:station","read":"builtin","absent":"unused"}`)
	for _, previews := range []bool{false, true} {
		_, trace := promptstats.WithTrace(context.Background(), "")
		p := newPromptInspector("id", previews, "", headers)
		snap, _ := snapshotPrompt(body, body, 100, trace, false, p)
		data, _ := json.Marshal(snap.Capture)
		if strings.Contains(string(data), "never-store") || strings.Contains(string(data), "unused") || strings.Contains(string(data), "private") != previews || snap.Capture.Retrieval == "" {
			t.Fatal(string(data))
		}
		var costs []string
		for _, item := range snap.Capture.Items {
			if item.Kind == "schema" || item.Kind == "skill" {
				costs = append(costs, item.Label+"/"+item.Source)
			}
			if item.Label == "chosen" && item.Kind == "skill" && strings.Contains(item.Preview, "private") {
				t.Fatal("user tail counted as a skill")
			}
		}
		if strings.Join(costs, ",") != "catalog/OMP · 目录,custom/OMP · 目录,read/builtin,embedded/OMP · 目录,chosen/OMP · 用户调用,build/OMP · skill://,weather/MCP:station" {
			t.Fatal(costs)
		}
	}
}

func TestContextItemLimits(t *testing.T) {
	p := newPromptInspector("id", true, "", nil)
	text := strings.Repeat("图", 100)
	for i := 0; i <= maxContextItems; i++ {
		p.add(dialogue, "message", "user", "", []byte(text), 600, text)
	}
	var size int
	for _, item := range p.capture.Items {
		if !utf8.ValidString(item.Preview) || len(item.Preview) > 256 {
			t.Fatal("invalid preview")
		}
		size += len(item.Preview)
	}
	if size > 32<<10 || size < 32000 || len(p.capture.Items) != maxContextItems || !p.capture.Truncated {
		t.Fatal(size, len(p.capture.Items))
	}
}
