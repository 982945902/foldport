package history

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"foldport/internal/ompwire"
)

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
