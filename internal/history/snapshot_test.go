package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"foldport/internal/ompwire"
)

func TestSnapshotCompactImageBudget(t *testing.T) {
	const owner = "native"
	const summary = "Resolved the stream ordering failure by retaining one owner for each response."
	const reminder = `{"type":"input_text","text":"<system-reminder>Today: Dec 15</system-reminder>"}`
	const header = `{"type":"input_text","text":"Original compact summary"}`
	const omission = `{"type":"input_text","text":"[1 image omitted: provider image limit]"}`
	const both = `{"type":"input_text","text":"[2 images omitted: provider image limit]"}`
	frame := func(data string) string {
		return fmt.Sprintf(`{"type":"input_image","detail":"auto","image_url":"data:image/png;base64,%s"}`, base64.StdEncoding.EncodeToString([]byte(data)))
	}
	f1, f2 := frame("one"), frame("two")
	journal := filepath.Join(t.TempDir(), "session.jsonl")
	data := fmt.Sprintf(`{"type":"session","id":"native"}
{"type":"compaction","method":"snapcompact","summary":"Original compact summary","id":"compact","preserveData":{"snapcompact":{"frames":[{"data":"blob:sha256:%x","mimeType":"image/png"},{"data":"blob:sha256:%x","mimeType":"image/png"}]}}}
{"type":"message","id":"tip","parentId":"compact"}
{"type":"message","id":"next","parentId":"tip"}
{"type":"message","id":"other","parentId":"compact"}
`, sha256.Sum256([]byte("one")), sha256.Sum256([]byte("two")))
	if err := os.WriteFile(journal, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, store := context.Background(), triggerStore(t)
	p := DefaultPolicy()
	p.Author, p.TokenTrigger, p.KeepRecent, p.SnapshotJournal = "model", true, 3, journal
	p = p.WithWindow(50000, &Nudges{})
	b := ompwire.Branch{Tip: "tip", Boundary: "compact", Lineage: "root"}
	s := &BranchSnapshot{}
	original := strings.Repeat("historical evidence ", 1200)
	run := func(question string, parts ...string) []byte {
		t.Helper()
		body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":[%s]},{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"active"}]}`, strings.Join(parts, ","), question, original, strings.Repeat("tail", 32000))
		out, err := Project(ctx, store, owner, 0, body, p.WithBranchSnapshot(s, b))
		if err != nil {
			t.Fatal(err)
		}
		wantRoot := strings.Replace(strings.Join(parts, ","), omission+","+omission, both, 1)
		if !bytes.Contains(out, []byte(wantRoot)) {
			t.Fatal("rewrote incoming root")
		}
		return out
	}
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	id := pattern.Find(run("original", reminder, header, f1, f2))
	if id == nil {
		t.Fatal("no offer")
	}
	if _, err := SubmitSummary(ctx, store, owner, 0, p, string(id), "", summary); err != nil {
		t.Fatal(err)
	}
	check := func(out []byte, want bool) {
		t.Helper()
		if bytes.Contains(out, []byte(summary)) != want || bytes.Contains(out, []byte(original)) == want || want && pattern.Match(out) {
			t.Fatalf("replay=%t expected, got %.350s", want, out)
		}
	}
	check(run("original", reminder, header, f1, f2), true)
	b.Tip = "next"
	check(run("original", reminder, header, omission, f2), true)
	check(run("original", reminder, header, both), true)
	check(run("original", reminder, header, omission, omission), true)
	check(run("original", reminder, header, omission, omission), true)
	check(run("original", reminder, header, both, omission), false)
	check(run("original", reminder, header, omission), false)
	check(run("edited", reminder, header, omission, f2), false)
	check(run("original", reminder, header, omission, f1), false)
	check(run("original", reminder, header, both, f2), false)
	check(run("original", strings.Replace(reminder, "15", "16", 1), header, omission, f2), false)
	check(run("original", reminder, strings.Replace(header, "Original", "New", 1), omission, f2), false)
	check(run("original", reminder, header, f1, f2), true)
	b.Tip = "other"
	check(run("original", reminder, header, omission, f2), false)
}

func TestSnapshotReplaysOnlyAttestedShake(t *testing.T) {
	const owner = "native"
	const summary = "The original build output confirmed the package was built successfully and its manifest is complete."
	const marker = "[shaken ~7180 tokens — recover: local://77.log (region 1)]"
	old := strings.Repeat("original evidence ", 1600)
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "project")
	if err := os.Mkdir(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(projectDir, "date_native.jsonl")
	write := func(data string) {
		t.Helper()
		f, err := os.OpenFile(journal, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteString(data); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(fmt.Sprintf(`{"type":"session","id":"native"}
{"type":"message","id":"root"}
{"type":"message","id":"result","parentId":"root","message":{"role":"toolResult","toolCallId":"abc|fc","content":[{"type":"text","text":%q}]}}
`, old))
	s := &BranchSnapshot{}
	ctx := context.Background()
	store := triggerStore(t)
	p := DefaultPolicy()
	p.SnapshotDir = dir
	p.Author, p.TokenTrigger, p.KeepRecent = "model", true, 3
	p = p.WithWindow(50000, &Nudges{})
	b := ompwire.Branch{Tip: "result", Lineage: "root"}
	project := func(policy Policy, question, args, output string) []byte {
		t.Helper()
		body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":%q},{"type":"function_call","call_id":"abc","name":"bash","arguments":%q},{"type":"function_call_output","call_id":"abc","output":%q},{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"active"}]}`, question, args, output, strings.Repeat("tail", 32000))
		out, err := Project(ctx, store, owner, 0, body, policy)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run := func(output string) []byte { return project(p.WithBranchSnapshot(s, b), "start", "{}", output) }
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	id := pattern.Find(run(old))
	if id == nil {
		t.Fatal("missing offer")
	}
	ref, err := SubmitSummary(ctx, store, owner, 0, p, string(id), "", summary)
	if err != nil {
		t.Fatal(err)
	}
	check := func(out []byte, want bool) {
		t.Helper()
		if bytes.Contains(out, []byte(summary)) != want || want && (bytes.Contains(out, []byte(marker)) || pattern.Match(out)) {
			t.Fatalf("expected replay=%t, got %.300s", want, out)
		}
	}
	check(run(old), true)
	check(run(marker), false)
	write(fmt.Sprintf(`{"type":"custom","customType":"shake-delta-v1","id":"shake","parentId":"result","data":{"ops":[{"kind":"toolResult","level":"elide","toolCallId":"abc|fc","entryId":"result","replacement":%q}]}}
{"type":"message","id":"sibling","parentId":"result"}
`, marker))
	b.Tip = "shake"
	check(run(marker), true)
	check(run(marker), true)
	check(run(marker+" altered"), false)
	check(project(p, "start", "{}", marker), false)
	// A different owner's header must not attest this result, even when
	// every entry ID, parent and replacement in that journal matches.
	data, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	wrong := filepath.Join(dir, "other.jsonl")
	if err := os.WriteFile(wrong, bytes.Replace(data, []byte(`"native"`), []byte(`"other"`), 1), 0600); err != nil {
		t.Fatal(err)
	}
	other := p.WithBranchSnapshot(&BranchSnapshot{}, b)
	other.SnapshotDir, other.SnapshotJournal = "", wrong
	check(project(other, "start", "{}", old), true)
	check(project(other, "start", "{}", marker), false)
	if err := os.WriteFile(filepath.Join(projectDir, "copy_native.jsonl"), data, 0600); err != nil {
		t.Fatal(err)
	}
	duplicate := p.WithBranchSnapshot(&BranchSnapshot{}, b)
	check(project(duplicate, "start", "{}", old), true)
	check(project(duplicate, "start", "{}", marker), false)
	check(project(p.WithBranchSnapshot(s, b), "edited", "{}", marker), false)
	check(project(p.WithBranchSnapshot(s, b), "start", "{changed}", marker), false)
	check(run(marker), true)
	entry, err := store.Get(ctx, owner, ref)
	if err != nil || !strings.Contains(entry.Text, old) || strings.Contains(entry.Text, marker) {
		t.Fatal("archive did not retain original result", err)
	}
	const revised = "[shaken ~7180 tokens — recover: local://88.log (region 2)]"
	check(run(revised), false)
	write(fmt.Sprintf(`{"type":"custom","customType":"shake-delta-v1","id":"shake2","parentId":"shake","data":{"ops":[{"kind":"toolResult","level":"elide","toolCallId":"abc|fc","entryId":"result","replacement":%q}]}}
`, revised))
	b.Tip = "shake2"
	check(run(revised), true)
	check(run(marker), false)
	b.Tip = "sibling"
	check(run(marker), false)
	b.Tip = "result"
	check(run(old), true)
	b.Tip, b.Lineage = "shake", "fork"
	check(run(marker), false)
	write("{\"type\":\"compaction\",\"id\":\"compact\",\"parentId\":\"shake\"}\n")
	b.Tip, b.Boundary = "compact", "compact"
	check(run(marker), false)
}

func TestSnapshotReplaysAcrossModelReasoningChanges(t *testing.T) {
	const owner = "native"
	const toolSummary = "Parallel build and status checks both finished, and the assistant reported a successful build."
	const answerSummary = "The follow-up answer described the retained validation and the related status evidence."
	const reasoning = `{"type":"reasoning","id":"rs_old","summary":[{"type":"summary_text","text":"internal checkpoint"}]},`
	const reserialized = `{"id":"rs_new","summary":[],"type":"reasoning"},`
	const added = `{"type":"reasoning","id":"rs_extra","summary":[]},`
	build := strings.Repeat("original build evidence ", 900)
	answer := strings.Repeat("follow-up verification detail ", 2000)
	journalData := fmt.Sprintf(`{"type":"session","id":"native"}
{"type":"message","id":"root","message":{"role":"user","content":"build this project"}}
{"type":"message","id":"calls","parentId":"root","message":{"role":"assistant","content":[{"type":"toolCall","id":"build|fc","name":"bash","arguments":{"command":"make"}},{"type":"toolCall","id":"status|fc","name":"bash","arguments":{"command":"git status"}}]}}
{"type":"message","id":"status","parentId":"calls","message":{"role":"toolResult","toolCallId":"status|fc","content":[{"type":"text","text":"status result"}]}}
{"type":"message","id":"build","parentId":"status","message":{"role":"toolResult","toolCallId":"build|fc","content":[{"type":"text","text":%q}]}}
{"type":"message","id":"report","parentId":"build","message":{"role":"assistant","content":[{"type":"text","text":"both tools finished"}]}}
{"type":"message","id":"followup","parentId":"report","message":{"role":"user","content":"explain the verification"}}
{"type":"message","id":"answer","parentId":"followup","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}
{"type":"message","id":"tip","parentId":"answer"}
{"type":"message","id":"next","parentId":"tip"}
{"type":"message","id":"fork","parentId":"answer"}
`, build, answer)
	journal := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(journal, []byte(journalData), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, store := context.Background(), triggerStore(t)
	p := DefaultPolicy().WithWindow(50000, &Nudges{})
	p.Author, p.TokenTrigger, p.KeepRecent, p.SnapshotJournal = "model", true, 1, journal
	s := &BranchSnapshot{}
	b := ompwire.Branch{Tip: "tip", Lineage: "root"}
	tail := strings.Repeat("active request ", 20000)
	body := func(model, thought string) []byte {
		return fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":"build this project"},{"role":"assistant","content":"I will run both checks"},%s{"type":"function_call","call_id":"build","name":"bash","arguments":"{\"command\":\"make\"}"},{"type":"function_call","call_id":"status","name":"bash","arguments":"{\"command\":\"git status\"}"},{"type":"function_call_output","call_id":"status","output":"status result"},{"type":"function_call_output","call_id":"build","output":%q},{"role":"assistant","content":"both tools finished"},{"role":"user","content":"explain the verification"},{"role":"assistant","content":%q},{"role":"user","content":%q}],"model":%q}`, thought, build, answer, tail, model)
	}
	project := func(raw []byte, policy Policy) []byte {
		t.Helper()
		out, err := Project(ctx, store, owner, 0, raw, policy)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run := func(raw []byte) []byte {
		t.Helper()
		return project(raw, p.WithBranchSnapshot(s, b))
	}
	check := func(out []byte, tools, followup bool) {
		t.Helper()
		if bytes.Contains(out, []byte(toolSummary)) != tools || bytes.Contains(out, []byte(answerSummary)) != followup ||
			bytes.Contains(out, []byte(build)) == tools || bytes.Contains(out, []byte(answer)) == followup ||
			tools && (bytes.Contains(out, []byte(`"call_id":"status"`)) || bytes.Contains(out, []byte(`"content":"both tools finished"`))) {
			t.Fatalf("expected tool fold=%t and answer fold=%t, got %.400s", tools, followup, out)
		}
	}
	original := body("model-a", reasoning)
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	ids := pattern.FindAll(run(original), -1)
	if len(ids) != 2 {
		t.Fatalf("want two offers, got %q", ids)
	}
	for i, summary := range []string{toolSummary, answerSummary} {
		if _, err := SubmitSummary(ctx, store, owner, 0, p, string(ids[i]), "", summary); err != nil {
			t.Fatal(err)
		}
	}
	check(run(original), true, true)
	check(run(body("model-a", "")), false, false)
	check(run(body("model-a", reserialized)), false, false)
	check(project(body("model-b", ""), p), false, false)
	for _, thought := range []string{"", reserialized, reasoning + added} {
		out := run(body("model-b", thought))
		check(out, true, true)
		if thought != "" && !bytes.Contains(out, []byte(thought)) {
			t.Fatal("original reasoning items were rewritten")
		}
	}
	for _, edit := range [][2]string{
		{"build this project", "build another project"},
		{"I will run both checks", "I will omit one check"},
		{`\"make\"`, `\"make test\"`},
		{"status result", "changed status result"},
		{`"call_id":"status"`, `"call_id":"different"`},
		{"both tools finished", "one tool is still running"},
	} {
		for _, thought := range []string{reasoning, reserialized} {
			changed := bytes.ReplaceAll(body("model-b", thought), []byte(edit[0]), []byte(edit[1]))
			check(run(changed), false, false)
		}
	}
	for _, edit := range [][2]string{
		{"explain the verification", "explain the build"},
		{"follow-up verification detail", "modified verification detail"},
	} {
		changed := bytes.Replace(body("model-b", ""), []byte(edit[0]), []byte(edit[1]), 1)
		out := run(changed)
		if !bytes.Contains(out, []byte(toolSummary)) || bytes.Contains(out, []byte(answerSummary)) || !bytes.Contains(out, []byte(edit[1])) {
			t.Fatalf("edit to the follow-up should preserve only the tool fold, got %.400s", out)
		}
	}
	b.Tip = "next"
	later := bytes.Replace(body("model-b", ""), []byte(`],"model"`), []byte(`,{"role":"assistant","content":"recent answer"},{"role":"user","content":"next request"}],"model"`), 1)
	check(run(later), true, true)
	b.Tip = "fork"
	check(run(body("model-b", "")), false, false)
}

func TestSnapshotPendingReasoningAliasUsesBatchGate(t *testing.T) {
	const owner = "native"
	const summary = "The retained answer documents how to verify the ordering regression and interpret the result."
	const reasoning = `{"type":"reasoning","id":"rs_old","summary":[]},`
	journal := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(journal, []byte(`{"type":"session","id":"native"}
{"type":"message","id":"root"}
{"type":"message","id":"tip","parentId":"root"}
`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, store := context.Background(), triggerStore(t)
	p := DefaultPolicy().WithWindow(50000, &Nudges{})
	p.Author, p.TokenTrigger, p.BatchApplySubmitted, p.KeepRecent, p.SnapshotJournal = "model", true, true, 1, journal
	p = p.WithBranchSnapshot(&BranchSnapshot{}, ompwire.Branch{Tip: "tip", Lineage: "root"})
	original := strings.Repeat("old ", 12000)
	project := func(model, thought string, activeTokens int) []byte {
		t.Helper()
		body := fmt.Appendf(nil, `{"model":%q,"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":"start"},%s{"role":"assistant","content":%q},{"role":"user","content":%q}]}`, model, thought, original, strings.Repeat("now ", activeTokens))
		out, err := Project(ctx, store, owner, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	id := pattern.Find(project("model-a", reasoning, 23000))
	if id == nil {
		t.Fatal("missing offer")
	}
	if _, err := SubmitSummary(ctx, store, owner, 0, p, string(id), "", summary); err != nil {
		t.Fatal(err)
	}
	if out := project("model-a", reasoning, 23000); !bytes.Contains(out, []byte(original)) || bytes.Contains(out, []byte(summary)) {
		t.Fatal("expected a strictly matched pending fold below batch pressure")
	}
	p = p.WithWindow(50000, &Nudges{})
	if out := project("model-b", "", 23000); !bytes.Contains(out, []byte(original)) || bytes.Contains(out, []byte(summary)) || pattern.Match(out) {
		t.Fatal("pending alias was published or offered again below batch pressure")
	}
	if out := project("model-b", "", 36000); bytes.Contains(out, []byte(original)) || bytes.Count(out, []byte(summary)) != 1 || pattern.Match(out) {
		t.Fatal("verified pending alias did not apply at batch pressure")
	}
}
