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
