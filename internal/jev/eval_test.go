package jev

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/toolresult"
)

func TestHistoricalArgumentArchiveRoundTrip(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	groups, err := archive.OpenGroups(state, []string{"default"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()
	store, ok := groups.Store("default")
	if !ok {
		t.Fatal("missing default archive")
	}
	policy := DefaultPolicy()
	policy.TrimScripts = true
	const session = "argument-round-trip"
	payload := strings.Repeat("α\r\n\tquoted \"content\"\\tail\n", 512)
	input := []json.RawMessage{json.RawMessage(`{"role":"user","content":"Apply the changes"}`)}
	cases := []struct {
		id, name, key, prefix, metadata, status, namespace string
	}{
		{id: "patch", name: "edit", key: "input", prefix: "\x40@:open a.txt\n\x40@:find\nold\n\x40@:rep\n"},
		{id: "file", name: "write", key: "content", metadata: `,"path":"a.txt"`},
		{id: "shell", name: "bash", key: "command", prefix: "cat <<'END'\n"},
		{id: "python", name: "eval", key: "code", prefix: "# Python source\n", metadata: `,"language":"py","timeout":45`},
		{id: "failed", name: "edit", key: "input", status: `,"is_error":true`},
		{id: "service", name: "bash", key: "command", metadata: `,"name":"server"`},
		{id: "unsupported", name: "eval", key: "code", metadata: `,"language":"ruby"`},
		{id: "missing-path", name: "write", key: "content"},
		{id: "namespaced", name: "write", key: "content", metadata: `,"path":"a.txt"`, namespace: `,"namespace":"other"`},
	}
	var results []json.RawMessage
	for _, tc := range cases {
		raw, _ := json.Marshal(tc.prefix + payload)
		args := fmt.Sprintf(`{%q:%s%s}`, tc.key, raw, tc.metadata)
		input = append(input, json.RawMessage(fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":%q,"arguments":%q%s}`, tc.id, tc.name, args, tc.namespace)))
		results = append(results, json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"done"%s}`, tc.id, tc.status)))
	}
	input = append(input, results...)
	encode := func(input []json.RawMessage) []byte {
		wire, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":%s}`, wire)
	}
	project := func(owner string, body []byte, armed bool) []byte {
		views, err := Prepare(ctx, store, owner, 0, body, policy, armed)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := views.Render(ctx, body)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	active := encode(input)
	if got := project("active", active, true); !bytes.Equal(got, active) {
		t.Fatal("active arguments changed")
	}
	project("unowned", active, false)
	completed := bytes.Replace(active, []byte(`"call_id":"patch","output":"done"`), []byte(`"call_id":"patch","output":"done","status":"completed"`), 1)
	gotCompleted := project("completed", completed, true)
	if !bytes.Contains(gotCompleted, []byte("Foldport archived edit argument")) {
		t.Fatal("explicitly completed active edit did not get a receipt")
	}
	unpaired := encode(input[:len(input)-1])
	if got := project("unpaired", unpaired, true); !bytes.Equal(got, unpaired) {
		t.Fatal("an unpaired batch changed")
	}
	history := encode(append(input, json.RawMessage(`{"role":"user","content":"Review the changes"}`)))
	if got := project("active", history, true); !bytes.Equal(got, history) {
		t.Fatal("previously forwarded active arguments changed after the turn boundary")
	}
	out := project(session, history, true)
	if !bytes.Equal(out, project(session, history, true)) {
		t.Fatal("replay changed the historical view")
	}
	if got := project("unowned", history, true); !bytes.Equal(got, history) {
		t.Fatal("an unowned prior batch was projected")
	}
	changed := bytes.Replace(history, []byte(`"call_id":"patch","output":"done"`), []byte(`"call_id":"patch","output":"different result"`), 1)
	project("changed-result", history, true)
	changedView := project("changed-result", changed, true)
	if bytes.Contains(changedView, []byte("Foldport archived edit argument")) {
		t.Fatal("a changed result borrowed a saved argument receipt")
	}
	original, err := inspect(history, policy.ToolName)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := inspect(out, policy.ToolName)
	if err != nil {
		t.Fatal(err)
	}
	refs := make(map[string]string)
	for i, tc := range cases {
		before, after := original.byID[tc.id], projected.byID[tc.id]
		if i >= 4 {
			if after.args != before.args {
				t.Fatalf("%s arguments changed", tc.id)
			}
			continue
		}
		args, ok := (span{data: []byte(after.args)}).object()
		if !ok {
			t.Fatalf("%s arguments are invalid JSON", tc.id)
		}
		if tc.metadata != "" && !strings.HasSuffix(after.args, tc.metadata+"}") {
			t.Fatalf("%s metadata changed", tc.id)
		}
		_, suffix, found := strings.Cut(args.text(tc.key), "argument: ")
		ref, _, closed := strings.Cut(suffix, "]")
		if !found || !closed || len(after.args) >= len(before.args)/10 {
			t.Fatalf("%s has no compact receipt", tc.id)
		}
		refs[tc.id] = ref
		entry, err := store.Get(ctx, session, ref)
		if err != nil || entry.Kind != "tool_call" || entry.Text != tc.prefix+payload {
			t.Fatalf("%s original did not round-trip: %v", tc.id, err)
		}
	}
	t.Logf("historical request shrank from %d to %d bytes (%d bytes saved)", len(history), len(out), len(history)-len(out))

	views, err := Prepare(ctx, store, session, 0, history, policy, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(state, "groups", "default", "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Simulate a dangling saved view by deleting the target without running
	// the trigger that normally clears references on deletion.
	if _, err := db.Exec(`DROP TRIGGER jev_original_removed`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM archive_entries WHERE session=? AND ref=?`, session, refs["patch"]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE archive_entries SET body='wrong source' WHERE session=? AND ref=?`, session, refs["file"]); err != nil {
		t.Fatal(err)
	}
	var dangling string
	if err := db.QueryRow(`SELECT ref FROM jev_views WHERE session=? AND call_id=?`, session, evalScriptKey+"patch").Scan(&dangling); err != nil || dangling != refs["patch"] {
		t.Fatalf("missing dangling view fixture: %v", err)
	}
	checkFallback := func(wire []byte) {
		t.Helper()
		got, err := inspect(wire, policy.ToolName)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"patch", "file", "shell", "python"} {
			want := projected.byID[id].args
			if id == "patch" || id == "file" {
				want = original.byID[id].args
			}
			if got.byID[id].args != want {
				t.Fatalf("incorrect argument fallback for %s", id)
			}
		}
	}
	stale, _, err := views.Render(ctx, history)
	if err != nil {
		t.Fatal(err)
	}
	checkFallback(stale)
	checkFallback(project(session, history, true))
	for _, id := range []string{"patch", "file"} {
		var ref string
		if err := db.QueryRow(`SELECT ref FROM jev_views WHERE session=? AND call_id=?`, session, evalScriptKey+id).Scan(&ref); err != nil || ref != "" {
			t.Fatalf("invalid %s view was not cleared: %v", id, err)
		}
	}
}

func TestEvalReplayKeepsLegacyAndIsolatesUnverifiedOriginals(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	groups, err := archive.OpenGroups(state, []string{"default"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()
	store, ok := groups.Store("default")
	if !ok {
		t.Fatal("missing default archive")
	}
	const session = "eval-views"
	legacy := strings.Repeat("// legacy source\n", 140)
	corrupt := strings.Repeat("// invalid archive\n", 80)
	fresh := strings.Repeat("// fresh source\n", 80)
	historical := strings.Repeat("// previously sent\n", 80)
	input := []json.RawMessage{json.RawMessage(`{"role":"user","content":"Run the checks"}`)}
	var results []json.RawMessage
	for _, tc := range []struct{ id, code, output string }{
		{"legacy", legacy, "completed"}, {"corrupt", corrupt, ""},
		{"fresh", fresh, ""}, {"historical", historical, ""},
	} {
		args, _ := json.Marshal(map[string]string{"language": "js", "code": tc.code})
		input = append(input, json.RawMessage(fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":"eval","arguments":%q}`, tc.id, args)))
		results = append(results, json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":%q}`, tc.id, tc.output)))
	}
	wireInput, err := json.Marshal(append(input, results...))
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":%s}`, wireInput)
	policy := DefaultPolicy()
	policy.Trim = func(context.Context, string, []toolresult.TrimInput) map[int][]toolresult.LineRange { return nil }
	r, err := inspect(body, policy.ToolName)
	if err != nil || !r.ready {
		t.Fatalf("invalid Responses fixture: %v", err)
	}
	old := r.byID["legacy"]
	oldResult, _ := old.original()
	refs, err := store.PutBatch(ctx, session, []archive.Original{{Kind: "tool_call", Text: legacy}, {Kind: "tool_call", Text: corrupt}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitJevViews(ctx, session, 0, []archive.JevView{
		{CallID: evalScriptKey + "legacy", Proof: old.proof(oldResult) + legacyEvalScriptVersion, Ref: refs[0]},
		{CallID: "legacy"}, {CallID: "historical"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(state, "groups", "default", "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE archive_entries SET body='invalid' WHERE session=? AND ref=?`, session, refs[1]); err != nil {
		t.Fatal(err)
	}
	var forwarded []byte
	for range 2 {
		views, err := Prepare(ctx, store, session, 0, body, policy, true)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := views.Render(ctx, body)
		if err != nil {
			t.Fatal(err)
		}
		if forwarded != nil && !bytes.Equal(forwarded, out) {
			t.Fatal("the committed preview changed on replay")
		}
		forwarded = out
	}
	projected, err := inspect(forwarded, policy.ToolName)
	if err != nil || !projected.ready {
		t.Fatalf("invalid projected request: %v", err)
	}
	legacyScript, _ := readEvalScript(old)
	if got := projected.byID["legacy"].arguments.data; !bytes.Equal(got, legacyScript.replacement(refs[0], policy.ToolName)) {
		t.Fatal("legacy preview changed after the upgrade")
	}
	if !strings.Contains(projected.byID["fresh"].args, "Foldport archived eval script") {
		t.Fatal("an unverified original suppressed a different script")
	}
	for _, id := range []string{"corrupt", "historical"} {
		if projected.byID[id].args != r.byID[id].args {
			t.Fatalf("the %s script should stay verbatim", id)
		}
	}
}
