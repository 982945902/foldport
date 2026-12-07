package responses

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"foldport/internal/promptstats"
)

func TestPromptSnapshotOnlyCountsSurvivingReplacements(t *testing.T) {
	const summary = `{"role":"assistant","content":"[Foldport history fold: fp_AAAAAAAAAAAAAAAAAAAAAA]\nThe prior decision."}`
	const expanded = `{"role":"assistant","content":"[Foldport history fold: fp_BAAAAAAAAAAAAAAAAAAAAA]\nAlready expanded."}`
	const pointer = `"[Foldport archived tool output: fp_AAAAAAAAAAAAAAAAAAAAAA]\nfoldport_retrieve({\"ref\":\"fp_AAAAAAAAAAAAAAAAAAAAAA\"})"`
	const result = `{"type":"function_call_output","call_id":"visible","output":%s}`
	const call = `{"type":"function_call","call_id":"visible","name":"eval","arguments":%s}`
	const scriptView = `"{\"code\":\"// archived eval script\"}"`
	script := fmt.Sprintf(`%q`, `{"code":"`+strings.Repeat("script statement ", 128)+`"}`)
	original := []byte(fmt.Sprintf(`%q`, strings.Repeat("a verbose result ", 128)))
	originalMessage := []byte(fmt.Sprintf(`{"role":"assistant","content":%q}`, strings.Repeat("historical text ", 128)))
	media := fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,%s"}]}`, strings.Repeat("abcdef", 4096))
	before := fmt.Appendf(nil, `{"model":"example","instructions":"Use tools.","tools":[{"name":"read"}],"input":[%s,%s,%s,%s]}`, originalMessage, fmt.Sprintf(call, script), fmt.Sprintf(result, original), media)
	after := fmt.Appendf(nil, `{"model":"example","instructions":"Use tools.","tools":[{"name":"read"}],"input":[%s,%s,%s,%s,%s]}`, summary, fmt.Sprintf(call, scriptView), fmt.Sprintf(result, pointer), media,
		`{"role":"assistant","content":"[Foldport history fold: fp_CAAAAAAAAAAAAAAAAAAAAA]\nUnverified content."}`)
	_, trace := promptstats.WithTrace(context.Background(), "test-branch")
	trace.RecordHistory(promptstats.Weight(originalMessage), []byte(summary))
	trace.RecordHistory(promptstats.Weight(originalMessage), []byte(expanded))
	trace.RecordPointer("visible", "output", "visible-proof", original, []byte(pointer))
	trace.RecordPointer("visible", "arguments", "script-proof", []byte(script), []byte(scriptView))
	trace.RecordPointer("removed", "output", "removed-proof", original, []byte(pointer))
	s, folds := snapshotPrompt(before, after, 4096, trace, true)
	if len(folds) != 1 || folds[0].Ref != "fp_AAAAAAAAAAAAAAAAAAAAAA" || folds[0].Text != "The prior decision." {
		t.Fatalf("handoff includes summaries absent from the final owned projection: %+v", folds)
	}
	if s.Model != "example" || s.Window != 4096 || s.Parts["pointers"] == 0 || s.Parts["summaries"] == 0 || s.Parts["dialogue"] > 50 {
		t.Fatalf("unexpected composition: %+v", s)
	}
	if s.FoldTokens != promptstats.Tokens(promptstats.Weight(originalMessage)-promptstats.Weight([]byte(summary))) ||
		s.PointerTokens != promptstats.Tokens(promptstats.Weight(original)-promptstats.Weight([]byte(pointer))+promptstats.Weight([]byte(script))-promptstats.Weight([]byte(scriptView))) {
		t.Fatalf("invisible replacements affected savings: %+v", s)
	}
}

func TestPromptSnapshotCountsCompactHandoffAsSummary(t *testing.T) {
	const handoff = `{"type":"message","role":"user","content":[{"type":"input_text","text":"[Foldport compact handoff]\nArchived summaries for context. To read the original, call foldport_expand with the ref.\n\nfp_AAAAAAAAAAAAAAAAAAAAAA\nPrior summary carried across OMP compaction."}]}`
	body := fmt.Appendf(nil, `{"model":"example","input":[%s,{"role":"user","content":"next step"}]}`, handoff)
	_, trace := promptstats.WithTrace(context.Background(), "")
	s, folds := snapshotPrompt(body, body, 4096, trace, true)
	if s.Parts["summaries"] == 0 {
		t.Fatalf("expected compact handoff tokens in summaries bucket: %+v", s.Parts)
	}
	if len(folds) != 0 {
		t.Fatalf("compact handoff should not duplicate newly captured folds: %+v", folds)
	}
}
