package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
)

func TestJSONHistorySampling(t *testing.T) {
	var records, dict, paths []string
	for i := range 128 {
		kind, duration, extra := "ordinary", i, ""
		switch i {
		case 41:
			kind = "rare"
		case 62:
			duration = 99999
		case 71:
			extra = `,"unexpected":"extra field"`
		}
		row := fmt.Sprintf(`{"id":9007199254741%03d,"kind":%q,"duration":%d%s}`, i, kind, duration, extra)
		if i == 79 {
			row = strings.Replace(row, `"duration":79`, `"duration":null`, 1)
		}
		records = append(records, row)
		dict = append(dict, fmt.Sprintf(`"job-%d":%s`, i, row))
		paths = append(paths, fmt.Sprintf(`"internal/example/listing/file-%03d.go"`, i))
	}
	for _, tc := range []struct {
		name, text string
		rows       []string
	}{
		{"array", `[` + strings.Join(records, ",") + `]`, records},
		{"dictionary", `{` + strings.Join(dict, ",") + `}`, dict},
		{"listing", `{"cursor":"next","paths":[` + strings.Join(paths, ",") + `],"total":128}`, paths},
	} {
		preview := jsonHistoryPreview(tc.text)
		header, sample, ok := strings.Cut(preview, "\n")
		if !ok || !strings.Contains(header, "of 128 rows") || !json.Valid([]byte(sample)) || len(preview)*2 >= len(tc.text) {
			t.Fatalf("%s: invalid coverage or sample %s", tc.name, header)
		}
		for _, i := range []int{0, 63, 127} {
			if !strings.Contains(sample, tc.rows[i]) {
				t.Errorf("%s: missing row %d", tc.name, i)
			}
		}
		if tc.name == "listing" {
			if !strings.Contains(sample, `"cursor":"next"`) || !strings.Contains(sample, `"total":128`) {
				t.Fatal("lost pagination metadata")
			}
		} else {
			for _, i := range []int{41, 62, 71, 79} {
				if !strings.Contains(sample, tc.rows[i]) {
					t.Errorf("%s: lost anomaly in row %d", tc.name, i)
				}
			}
		}
	}
	for _, row := range []string{
		`{"id":1,"id":2}`, `{"error":"disk full"}`, `{"ok":false}`, `{"exit_code":2}`, `{"content":"source"}`,
		`{"value":{"nested":true}}`, `{"bad":`, `{"\u0065rror":"hidden"}`, `{"status":"failed"}`,
	} {
		if jsonHistoryPreview(`[`+strings.Join(records, ",")+`,`+row+`]`) != "" {
			t.Errorf("sampled protected or ambiguous record %s", row)
		}
	}
}

func TestJSONHistoryRecovery(t *testing.T) {
	ctx := context.Background()
	store, err := archive.Open(filepath.Join(t.TempDir(), "json.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var rows []string
	for i := range 200 {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"name":"task-%d"}`, i, i))
	}
	text := "[\n " + strings.Join(rows, ",\n ") + "\n]"
	encoded, _ := json.Marshal(text)
	parts := `[ { "type":"input_text", "text":` + string(encoded) + ` } ]`
	pair := func(id, name, args, output, flags string) string {
		return fmt.Sprintf(`,{"type":"function_call","namespace":"functions","call_id":%q,"name":%q,"arguments":%q},{"type":"function_call_output","call_id":%q,"output":%s%s}`, id, name, args, id, output, flags)
	}
	const args = `{"language":"js","code":"print(jobs)"}`
	old := pair("old", "eval", args, parts, "")
	tail := pair("new", "read", `{}`, `"`+strings.Repeat("z", 22000)+`"`, "")
	const boundary = `,{"role":"user","content":"next task"}`
	wire := func(items string) []byte {
		return []byte(`{"tools":[{"name":"foldport_retrieve","type":"function"}],"input":[{"role":"user","content":"list"}` + items + `]}`)
	}
	policy := DefaultPolicy()
	policy.CompactJSONHistory = true
	body := wire(old + boundary + tail)
	project := func(session string, b []byte, p Policy) Views {
		t.Helper()
		v, err := Prepare(ctx, store, session, 0, b, p, true)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	views := project("session", body, policy)
	out, n, err := views.Render(ctx, body)
	if err != nil || n != 1 || views.ToolSavings[2] <= 0 || !bytes.Contains(out, []byte(tail)) || !bytes.Contains(out, []byte("of 200 rows")) {
		t.Fatalf("expected one projected result and intact tail, got %d, %v", n, err)
	}
	var wireResult struct{ Input []json.RawMessage }
	var receipt struct{ Output string }
	if json.Unmarshal(out, &wireResult) != nil || len(wireResult.Input) != 6 || json.Unmarshal(wireResult.Input[2], &receipt) != nil || !archive.IsToolPointer(receipt.Output) {
		t.Fatal("JSON preview must be recognized for replay and prompt accounting")
	}
	t.Logf("eval JSON parts: %d -> %d wire bytes excluding unchanged tail", len(body)-len(tail), len(out)-len(tail))
	_, rest, _ := bytes.Cut(out, []byte(archive.ToolHeader))
	ref, _, _ := bytes.Cut(rest, []byte("]"))
	original := archive.Original{Kind: "tool_parts", Text: parts}
	if !sameEntry(ctx, store, "session", string(ref), original) || sameEntry(ctx, store, "other", string(ref), original) {
		t.Fatal("lost exact session-bound parts")
	}
	if again, _, err := project("session", body, policy).Render(ctx, body); err != nil || !bytes.Equal(again, out) {
		t.Fatal("changed preview on replay")
	}
	guided := policy
	guided.Memory = &ompwire.Memory{Kinds: ompwire.Consumed, Evidence: map[string]ompwire.NoteKinds{string(ref): ompwire.Consumed}}
	if got, n, err := project("session", body, guided).Render(ctx, body); err != nil || n != 1 || len(got) >= len(out) || !bytes.Contains(got, ref) {
		t.Fatal("consumed list did not reuse its exact tool_parts original")
	}
	guided.Memory.Evidence[string(ref)] |= ompwire.Constraint
	if got, n, err := project("session", body, guided).Render(ctx, body); err != nil || n != 0 || !bytes.Equal(got, body) {
		t.Fatal("sampled an explicitly protected listing")
	}
	for _, branch := range [][]byte{wire(old + tail), wire(old + boundary), bytes.Replace(body, []byte("task-39"), []byte("changed"), 1)} {
		if got, n, err := views.Render(ctx, branch); err != nil || n != 0 || !bytes.Equal(got, branch) {
			t.Fatal("changed active, recent or mismatched result")
		}
	}
	for _, tc := range []struct {
		name, args, flags string
	}{
		{"read", args, ""}, {"foldport_retrieve", args, ""}, {"bash", args, ""}, {"mcp__other__eval", args, ""},
		{"eval", `{"code":"print(await read(path))"}`, ""}, {"eval", `{"code":"tool.foldport_expand(x)"}`, ""},
		{"eval", args, `,"is_error":true`}, {"glob", `{}`, `,"status":"in_progress"`},
	} {
		b := wire(pair("old", tc.name, tc.args, string(encoded), tc.flags) + boundary + tail)
		if got, n, err := project("protected", b, policy).Render(ctx, b); err != nil || n != 0 || !bytes.Equal(got, b) {
			t.Fatalf("changed protected %s %s %s", tc.name, tc.args, tc.flags)
		}
	}
	listing := pair("a", "glob", `{}`, string(encoded), "")
	b := wire(listing + boundary + tail)
	if got, n, err := project("session", b, policy).Render(ctx, b); err != nil || n != 1 || !bytes.Contains(got, []byte("of 200 rows")) {
		t.Fatal("native listing was not sampled")
	}
	policy.ExcludeTools = []string{"functions.glob"}
	for _, p := range []Policy{DefaultPolicy(), policy} {
		if got, n, err := project("session", b, p).Render(ctx, b); err != nil || n != 0 || !bytes.Equal(got, b) {
			t.Fatal("changed an excluded or disabled listing")
		}
	}
	policy.ExcludeTools = nil
	policy.DeduplicateHistory = true
	duplicate := pair("b", "glob", `{}`, string(encoded), "")
	b = wire(listing + duplicate + boundary + tail)
	v := project("repeat", b, policy)
	if got, n, err := v.Render(ctx, b); err != nil || n != 1 || !bytes.Contains(got, []byte(duplicate)) {
		t.Fatal("sample displaced a full duplicate witness")
	}
}
