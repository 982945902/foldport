package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/promptstats"
)

func TestDuplicateSurvivors(t *testing.T) {
	groups, err := archive.OpenGroups(t.TempDir(), []string{"default"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()
	store, _ := groups.Store("default")
	ctx := context.Background()
	policy := DefaultPolicy()
	policy.DeduplicateHistory = true
	policy.ExcludeTools = []string{"ls"}
	const args = `{"pattern":"payment"}`
	search := strings.Repeat("pkg/a.go:70: payment\n", 75)
	pair := func(id, name, arguments, text string) string {
		return fmt.Sprintf(`,{"type":"function_call","call_id":%q,"name":%q,"arguments":%q},{"type":"function_call_output","call_id":%q,"output":%q}`, id, name, arguments, id, text)
	}
	old := pair("first", "grep", args, search)
	newer := pair("second", "grep", args, search)
	tail := pair("active", "read", `{"path":"a.go"}`, strings.Repeat("active source\n", 1800))
	request := func(old, newer, tail string) []byte {
		return []byte(`{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":[{"role":"user","content":"search"}` + old + `,{"role":"user","content":"compare"}` + newer + tail + `]}`)
	}
	body := request(old, newer, tail)
	views, err := Prepare(ctx, store, "survivors", 0, body, policy, true)
	if err != nil {
		t.Fatal(err)
	}
	for label, branch := range map[string][]byte{
		"newer folded":    request(old, "", tail),
		"newer changed":   request(old, pair("second", "grep", args, search+"changed"), tail),
		"older changed":   request(pair("first", "grep", args, search+"changed"), newer, tail),
		"changed command": request(old, pair("second", "grep", `{}`, search), tail),
		"reordered":       request(newer, old, tail),
		"tail folded":     request(old, newer, ""),
		"same turn":       request("", old+newer, tail),
		"duplicate ID":    request(old, newer+newer, tail),
	} {
		out, count, err := views.Render(ctx, branch)
		if err != nil || count != 0 || !bytes.Equal(out, branch) {
			t.Errorf("%s: invalid projection, count %d, err %v", label, count, err)
		}
	}
	measured, trace := promptstats.WithTrace(ctx, "lineage")
	out, count, err := views.Render(measured, body)
	if err != nil || count != 1 || !bytes.Contains(out, []byte(newer+tail)) {
		t.Fatalf("newest copy or active read changed: %d, %v", count, err)
	}
	projected, err := inspect(out, policy.ToolName)
	if err != nil || !projected.ready {
		t.Fatalf("invalid projected request: %v", err)
	}
	value := projected.byID["first"].output.data
	before, _ := json.Marshal(search)
	if got, want := trace.MatchPointer("first", "output", value), promptstats.Weight(before)-promptstats.Weight(value); got != want || got <= 0 {
		t.Fatalf("incorrect savings: got %d want %d", got, want)
	}
	for i, tc := range []struct{ name, args, output string }{
		{"read", args, search}, {"ls", args, search}, {"foldport_retrieve", args, search},
		{"bash", `{"command":"git show HEAD:README"}`, search},
		{"grep", args, search + "permission denied"}, {"find", args, search + "fatal: unavailable"},
		{"mcp__foreign__grep", args, search}, {"glob", args, "too small"},
	} {
		a, b := pair("a", tc.name, tc.args, tc.output), pair("b", tc.name, tc.args, tc.output)
		body := request(a, b, tail)
		views, err := Prepare(ctx, store, fmt.Sprintf("guard-%d", i), 0, body, policy, true)
		if err != nil {
			t.Fatal(err)
		}
		out, count, err := views.Render(ctx, body)
		if err != nil || count != 0 || !bytes.Equal(body, out) {
			t.Errorf("compressed protected %s, count %d, err %v", tc.name, count, err)
		}
	}
}

func TestOversizedSingleLineHistory(t *testing.T) {
	groups, err := archive.OpenGroups(t.TempDir(), []string{"default"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()
	store, _ := groups.Store("default")
	ctx := context.Background()
	policy := DefaultPolicy()
	policy.DeduplicateHistory = true
	// A one-line document above the model trimmer's batch limit. Neither a
	// changed last byte nor a failed status may share its display decision.
	text := `{"matches":[` + strings.Repeat(`"path/to/payment.go",`, 1600) + `"unique-end"]}`
	parts := fmt.Sprintf(`[ { "type":"input_text", "text":%q } ]`, text)
	request := func(a, b, status string) []byte {
		return []byte(fmt.Sprintf(`{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":[
			{"role":"user","content":"before"},
			{"type":"function_call","name":"glob","arguments":"{}","call_id":"old"},
			{"type":"function_call_output","call_id":"old","output":%s%s},
			{"role":"user","content":"again"},
			{"type":"function_call","name":"glob","arguments":"{}","call_id":"new"},
			{"type":"function_call_output","call_id":"new","output":%s}]}`, a, status, b))
	}
	for _, tc := range []struct {
		label string
		body  []byte
	}{
		{"unique", request(parts, strings.Replace(parts, "unique-end", "unique-new", 1), "")},
		{"failed", request(parts, parts, `,"is_error":true`)},
		{"incomplete", request(parts, parts, `,"status":"in_progress"`)},
		{"duplicate", request(parts, parts, "")},
	} {
		views, err := Prepare(ctx, store, tc.label, 0, tc.body, policy, true)
		if err != nil {
			t.Fatal(err)
		}
		// A downstream projection can normalize part whitespace. Retrieval
		// must still restore the source array, including its original spacing.
		compact, err := json.Marshal(json.RawMessage(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		out, count, err := views.Render(ctx, compact)
		if err != nil {
			t.Fatal(err)
		}
		if tc.label != "duplicate" {
			if count != 0 || !bytes.Equal(out, compact) {
				t.Fatalf("changed %s oversized result", tc.label)
			}
			continue
		}
		if count != 1 || bytes.Count(out, []byte("unique-end")) != 1 {
			t.Fatal("expected one surviving full result")
		}
		_, after, _ := bytes.Cut(out, []byte(archive.ToolHeader))
		ref, _, _ := bytes.Cut(after, []byte("]"))
		if !sameEntry(ctx, store, tc.label, string(ref), archive.Original{Kind: "tool_parts", Text: parts}) {
			t.Fatal("retrieved parts lost original formatting")
		}
		t.Logf("two identical one-line JSON results: %d -> %d wire bytes", len(compact), len(out))
	}
}
