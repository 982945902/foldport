package responses

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"foldport/internal/promptstats"
)

func TestPromptSnapshotReasoning(t *testing.T) {
	item := `{"type":"reasoning","encrypted_content":"abc","summary":[]}`
	sent := []byte(`{"input":[` + item + `]}`)
	s, _ := snapshotPrompt([]byte(`{"input":[]}`), sent, 0, nil, false, nil)
	if s.Reasoning == nil || s.Reasoning.Count != 1 || s.Reasoning.Bytes != len(item) || s.Reasoning.EncryptedBytes != 3 || s.Parts["other"] != s.SentTokens {
		t.Fatalf("incorrect reasoning subset %+v", s)
	}
}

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
	s, folds := snapshotPrompt(before, after, 4096, trace, true, nil)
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
	s, folds := snapshotPrompt(body, body, 4096, trace, true, nil)
	if s.Parts["summaries"] == 0 {
		t.Fatalf("expected compact handoff tokens in summaries bucket: %+v", s.Parts)
	}
	if len(folds) != 0 {
		t.Fatalf("compact handoff should not duplicate newly captured folds: %+v", folds)
	}
}

func TestPromptSnapshotCountsBranchNotesWithoutCreditingFoldSavings(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":[{"type":"input_text","text":"[Foldport branch notes]\nA prior decision."}]},{"role":"user","content":"why?"}]}`)
	_, trace := promptstats.WithTrace(context.Background(), "")
	s, folds := snapshotPrompt(body, body, 4096, trace, true, nil)
	if s.Parts["summaries"] == 0 || s.Parts["dialogue"] == 0 || s.FoldTokens != 0 || len(folds) != 0 {
		t.Fatalf("branch notes changed compression credit or history: %+v", s)
	}
}

func TestHandoffPreservesDistinctContextWithoutChangingMeasurement(t *testing.T) {
	texts := []string{
		"Keep the import read-only until the owner approves.",
		"The source is orders.csv.",
		"Parsing batch 12 of the import in staging.",
		"Use the Berlin timezone for the timestamps.",
		"Parsing batch 13 of the import in staging.",
		"Parsing batch 14 of the import in staging.",
		"Parsing batch 14 of the import in staging.",
	}
	var items []string
	var folds []promptstats.HandoffFold
	for i, text := range texts {
		ref := fmt.Sprintf("fp_%cAAAAAAAAAAAAAAAAAAAAA", 'A'+i)
		folds = append(folds, promptstats.HandoffFold{Ref: ref, Text: text})
		items = append(items, fmt.Sprintf(`{"role":"assistant","content":"[Foldport history fold: %s]\n%s"}`, ref, text))
	}
	body := fmt.Appendf(nil, `{"input":[%s]}`, strings.Join(items, ","))
	measure := func(capture bool) (promptstats.Snapshot, []promptstats.HandoffFold) {
		_, trace := promptstats.WithTrace(context.Background(), "test-branch")
		for _, item := range items {
			trace.RecordHistory(promptstats.Weight([]byte(item))+100, []byte(item))
		}
		return snapshotPrompt(body, body, 4096, trace, capture, nil)
	}
	with, got := measure(true)
	without, disabled := measure(false)
	with.At = without.At
	if len(disabled) != 0 || !reflect.DeepEqual(with, without) || with.FoldTokens != promptstats.Tokens(100*len(items)) {
		t.Fatalf("capture changed prompt accounting: %+v vs %+v, disabled folds: %+v", with, without, disabled)
	}
	want := []promptstats.HandoffFold{folds[0], folds[1], folds[3], folds[6]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestHandoffRefreshesBothRefAndExcerpt(t *testing.T) {
	var m promptMeasure
	m.keepFold("a", "Obsolete")
	m.keepFold("b", "Current")
	m.keepFold("c", "Unrelated")
	m.keepFold("a", " Current\n")
	m.keepFold("d", " \n")
	want := []promptstats.HandoffFold{{Ref: "c", Text: "Unrelated"}, {Ref: "a", Text: "Current"}}
	if !reflect.DeepEqual(m.folds, want) {
		t.Fatalf("got %+v, want %+v", m.folds, want)
	}
}

func TestHandoffKeepsBothEndsWithinByteLimit(t *testing.T) {
	var m promptMeasure
	exact := strings.Repeat("界", 128)
	m.keepFold("a", exact)
	m.keepFold("b", "Start "+strings.Repeat("𠮷", 140)+" end")
	if len(m.folds) != 2 || m.folds[0].Text != exact {
		t.Fatalf("changed excerpt at byte limit: %+v", m.folds)
	}
	text := m.folds[1].Text
	if len(text) > 384 || !utf8.ValidString(text) || !strings.HasPrefix(text, "Start ") || !strings.Contains(text, "…") || !strings.HasSuffix(text, " end") {
		t.Fatalf("invalid bounded excerpt: %q", text)
	}
}

func TestHandoffKeepsRecentDistinctFolds(t *testing.T) {
	var m promptMeasure
	for _, text := range []string{"first", "中", "丰", "third", "last"} {
		m.keepFold(text, text)
	}
	if len(m.folds) != 4 || m.folds[0].Text != "中" || m.folds[3].Text != "last" {
		t.Fatalf("distinct UTF-8 excerpts lost recency: %+v", m.folds)
	}
}
