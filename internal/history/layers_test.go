package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
)

func TestLayeredSummariesPreserveOriginals(t *testing.T) {
	ctx := context.Background()
	const owner = "layered"
	state := t.TempDir()
	open := func(dir string) *archive.Store {
		groups, err := archive.OpenGroups(dir, []string{"work"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = groups.Close() })
		s, _ := groups.Store("work")
		return s
	}
	store := open(state)
	policy := DefaultPolicy().WithWindow(60000, &Nudges{})
	policy.Author, policy.KeepRecent, policy.TokenTrigger, policy.ReplayOfferNotices = "model", 1, true, true
	policy.SummaryBudgetTokens = 1000
	const count = 7
	var items, source, summaries []string
	for i := range count {
		items = append(items, fmt.Sprintf(`{"role":"user","content":"preserve user %d"}`, i))
		original := fmt.Sprintf(`{"role":"assistant","content":%q}`, fmt.Sprintf("task %d raw ", i)+strings.Repeat("history ", 2700))
		items = append(items, original)
		source = append(source, original)
		summaries = append(summaries, fmt.Sprintf("Case %d was investigated.\n%s\n`src/payments.go:42` RETRY_LIMIT=3\n%s\nVerification pending for case %d.", i, strings.Repeat("irrelevant notes ", 34), strings.Repeat("过往分析 ", 60), i))
	}
	items = append(items, fmt.Sprintf(`{"role":"user","content":%q}`, strings.Repeat("protected ", 2700)))
	const retrieve = `{"type":"function","name":"foldport_retrieve"}`
	const submit = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}`
	build := func(tools string, extra ...string) []byte {
		return fmt.Appendf(nil, `{"tools":[%s],"input":[%s]}`, tools, strings.Join(append(items, extra...), ","))
	}
	body := build(retrieve + "," + submit)
	project := func(s *archive.Store, wire []byte, p Policy) []byte {
		t.Helper()
		out, err := Project(ctx, s, owner, 0, wire, p)
		if err != nil || !json.Valid(out) {
			t.Fatalf("invalid projection: %v", err)
		}
		return out
	}
	ids := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`).FindAllString(string(project(store, body, policy)), -1)
	if len(ids) != count {
		t.Fatalf("got %d grants", len(ids))
	}
	var refs []string
	for i, id := range ids {
		ref, err := SubmitSummary(ctx, store, owner, 0, policy, id, fmt.Sprintf("Topic %d", i), summaries[i])
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	decode := func(out []byte) []json.RawMessage {
		var r struct{ Input []json.RawMessage }
		if err := json.Unmarshal(out, &r); err != nil {
			t.Fatal(err)
		}
		return r.Input
	}
	control := policy
	control.SummaryBudgetTokens = 0
	whole := project(store, body, control)
	short := project(store, body, policy)
	if len(short) >= len(whole) || !bytes.Equal(short, project(store, body, policy)) {
		t.Fatal("expected stable reduction")
	}
	fullItems, shortItems := decode(whole), decode(short)
	if len(shortItems) != len(items) || len(fullItems) != len(items) {
		t.Fatal("summary overlay changed input positions")
	}
	pattern := regexp.MustCompile(`Full summary via foldport_retrieve: (fp_[a-zA-Z0-9_-]{22})`)
	var saved string
	for i, ref := range refs {
		at := 2*i + 1
		if string(shortItems[at-1]) != items[at-1] || SummaryRef(shortItems[at]) != ref {
			t.Fatal("changed user constraint or original ref")
		}
		expanded, err := Expand(ctx, store, owner, ref)
		if err != nil || len(expanded) != 1 || string(expanded[0]) != source[i] {
			t.Fatal("original was not directly expandable")
		}
		if i >= count-recentSummaries {
			if !bytes.Equal(fullItems[at], shortItems[at]) {
				t.Fatal("compressed a recent summary")
			}
			continue
		}
		m := pattern.FindSubmatch(shortItems[at])
		if len(m) != 2 || !bytes.Contains(shortItems[at], []byte("RETRY_LIMIT=3")) || !bytes.Contains(shortItems[at], []byte("Verification pending")) {
			t.Fatal("missing recovery, identifier or outcome")
		}
		fullRef := string(m[1])
		if i == 0 {
			saved = fullRef
		}
		entry, err := store.Get(ctx, owner, fullRef)
		if err != nil || entry.Text != string(fullItems[at]) {
			t.Fatal("failed to restore the complete summary")
		}
		if _, err = store.Get(ctx, "sibling", fullRef); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("summary crossed session scope")
		}
		if _, err = Expand(ctx, store, owner, fullRef); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("summary ref presented as raw history")
		}
	}
	for _, tools := range []string{submit, `{"type":"function","name":"foldport_retrieve","defer_loading":true}`, retrieve + "," + retrieve} {
		forwarded := decode(project(store, build(tools), policy))
		if !bytes.Equal(forwarded[1], fullItems[1]) {
			t.Fatal("shortened without unambiguous retrieval")
		}
	}
	changed := bytes.Replace(body, []byte("task 0 raw"), []byte("new branch"), 1)
	if out := project(store, changed, policy); bytes.Contains(out, []byte(saved)) || bytes.Contains(out, []byte(refs[0])) {
		t.Fatal("sibling branch saw stale summary")
	}
	args := fmt.Sprintf(`{"summaries":[{"offer_id":%q,"topic":"Topic 0","summary":%q}]}`, ids[0], summaries[0])
	call := fmt.Sprintf(`{"type":"function_call","name":"foldport_submit_summary","call_id":"receipt","arguments":%q}`, args)
	result := fmt.Sprintf(`{"type":"function_call_output","call_id":"receipt","output":%q}`, fmt.Sprintf(`{"results":[{"offer_id":%q,"ref":%q}]}`, ids[0], refs[0]))
	withReceipt := decode(project(store, build(retrieve, call, result), policy))
	if !bytes.Contains(withReceipt[len(items)], []byte(saved)) || string(withReceipt[len(items)+1]) != result {
		t.Fatal("receipt replay no longer points to the full first-level summary")
	}
	// Consumed evidence can be compacted even inside the four recent folds.
	// A protection on the first fold vetoes normal layering under pressure.
	guided := policy
	guided.Memory = &ompwire.Memory{Kinds: ompwire.Consumed | ompwire.Open, Evidence: map[string]ompwire.NoteKinds{
		refs[0]: ompwire.Open | ompwire.Consumed, refs[count-1]: ompwire.Consumed,
	}}
	guidedItems := decode(project(store, body, guided))
	if !bytes.Equal(guidedItems[1], fullItems[1]) || !bytes.Contains(guidedItems[2*count-1], []byte("Already analyzed")) {
		t.Fatal("open evidence was lost or the recent consumed fold stayed verbose")
	}
	lastRef := pattern.FindSubmatch(guidedItems[2*count-1])
	if len(lastRef) != 2 {
		t.Fatal("missing full summary reference")
	}
	if full, err := store.Get(ctx, owner, string(lastRef[1])); err != nil || full.Text != string(fullItems[2*count-1]) {
		t.Fatal("consumed summary was not recoverable")
	}
	if got := decode(project(store, build(submit), guided)); !bytes.Equal(got[2*count-1], fullItems[2*count-1]) {
		t.Fatal("consumption removed details without a recovery tool")
	}
	guided.MemoryItems = map[int]ompwire.NoteKinds{1: ompwire.Open}
	if got := decode(project(store, body, guided)); string(got[1]) != source[0] || !bytes.Equal(got[3], guidedItems[3]) {
		t.Fatal("reopening a cited original must preserve neighbouring folds")
	}
	if !bytes.Equal(project(store, body, policy), short) {
		t.Fatal("withdrawing notes changed the stored fold")
	}
	// Restoring a portable session keeps both paths, even before a new projection.
	backup := filepath.Join(t.TempDir(), "portable.sqlite")
	if err := os.WriteFile(backup, nil, 0600); err != nil {
		t.Fatal(err)
	}
	manifest := archive.SessionBackup{Session: owner, Group: "work", Profile: "migrated"}
	if err := archive.ExportSession(ctx, state, backup, manifest); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	restored := open(target)
	if err := archive.ImportSession(ctx, target, backup, manifest); err != nil {
		t.Fatal(err)
	}
	if entry, err := restored.Get(ctx, owner, saved); err != nil || entry.Text != string(fullItems[1]) {
		t.Fatal("summary missing after portable restore")
	}
	if out := project(restored, body, policy); !bytes.Equal(out, short) {
		t.Fatal("projection changed after portable restore")
	}
}

func TestLayeredSummaryLimits(t *testing.T) {
	ctx := context.Background()
	store := triggerStore(t)
	const tools = `{"tools":[{"type":"function","name":"foldport_retrieve"}]}`
	var views []archive.FoldView
	for i := range 7 {
		views = append(views, archive.FoldView{First: i, Past: i + 1, Ref: exampleRef, Summary: strings.Repeat("多语言验证", 120), Temporary: i == 0})
	}
	views[1].Summary = strings.Repeat("abc ", 90)
	layer, err := LayerSummaries(ctx, store, "scope", views, 512, []byte(tools), nil)
	if err != nil || layer[0].FullRef != "" || layer[1].FullRef != "" || layer[2].FullRef == "" {
		t.Fatalf("expiry or savings gate failed: %v", err)
	}
	if excerpt := summaryExcerpt(views[2].Summary); len(excerpt) > excerptBytes || !utf8.ValidString(excerpt) {
		t.Fatal("split UTF-8 or exceeded excerpt size")
	}
	for _, extra := range []string{`"tool_choice":"none"`, `"context_management":[]`, `"tool_choice":{"type":"function","name":"another"}`} {
		if canRetrieveSummary([]byte(`{` + extra + `,` + tools[1:])) {
			t.Fatal("retrieval unavailable but summary would be shortened")
		}
	}
	p := DefaultPolicy()
	p.Author = "model"
	p.TokenTrigger = true
	p.SummaryBudgetTokens = -1
	if err := p.Validate(); err == nil {
		t.Fatal("negative summary budget accepted")
	}
	cancelled, cancel := context.WithTimeout(ctx, time.Minute)
	cancel()
	if layer, err := LayerSummaries(cancelled, store, "scope", views, 512, []byte(tools), nil); err == nil || layer != nil {
		t.Fatal("unconfirmed recovery ref returned after cancellation")
	}
}
