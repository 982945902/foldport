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
		if !bytes.Contains(out, []byte(strings.Join(parts, ","))) {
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
