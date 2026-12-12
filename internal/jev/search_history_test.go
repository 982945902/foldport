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

func TestHistoricalSearchReceipts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "receipts.sqlite")
	const args = `{"items":[{"query":"old"},{"query":"other"}]}`
	const first = `{"ref":"first","kind":"tool","snippet":"保留第一条"}`
	const second = `{"ref":"other","original_ref":"other-source","source":"original","snippet":"another top hit","line":97,"offset":518}`
	hits := `[` + first + `,{"ref":"detail","kind":"tool","line":42,"offset":101,"snippet":"` + strings.Repeat("hidden-needle ", 350) + `"}]`
	batch := `{"results":[{"hits":` + hits + `,"truncated":true},{"hits":[` + second + `]}]}`
	makeWire := func(name, receipt, flags string, user bool, tail int) []byte {
		boundary := ""
		if user {
			boundary = `,{"role":"user","content":"new task"}`
		}
		return fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":[{"role":"user","content":"search archive"},{"type":"function_call","call_id":"old","name":%q,"arguments":%q},{"type":"function_call_output","call_id":"old","output":%q%s}%s,{"type":"function_call","call_id":"new","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"new","output":%q}]}`, name, args, receipt, flags, boundary, strings.Repeat("z", tail))
	}
	const name = "foldport_search_batch"
	wire := makeWire(name, batch, "", true, 22000)
	var previous []byte
	for range 2 {
		store, err := archive.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		p := DefaultPolicy()
		p.CompactSearchHistory = true
		v, err := Prepare(ctx, store, "scope", 0, wire, p, true)
		if err != nil {
			t.Fatal(err)
		}
		out, n, err := v.Render(ctx, wire)
		if err != nil || n != 1 || len(out) >= len(wire) || v.ToolSavings[2] <= 0 {
			t.Fatalf("expected one recoverable search receipt: %d %v", n, err)
		}
		if previous != nil && !bytes.Equal(previous, out) {
			t.Fatal("restart changed receipt")
		}
		previous = out
		var result struct{ Input []struct{ Output string } }
		if json.Unmarshal(out, &result) != nil || len(result.Input) != 6 {
			t.Fatal("invalid projection")
		}
		display := result.Input[2].Output
		if !archive.IsToolPointer(display) || !strings.Contains(display, first) || !strings.Contains(display, second) || !strings.Contains(display, `"truncated":true`) || !strings.Contains(display, `"ref":"detail","kind":"tool","line":42,"offset":101`) || strings.Contains(display, "hidden-needle") {
			t.Fatal("lost first hits, references or offsets")
		}
		ref, _, _ := strings.Cut(strings.TrimPrefix(display, archive.ToolHeader), "]")
		entry, err := store.Get(ctx, "scope", ref)
		if err != nil || entry.Text != batch {
			t.Fatal("lost stored search response")
		}
		if found, err := store.Search(ctx, "scope", "hidden-needle", 3); err != nil || len(found) != 0 {
			t.Fatal("search result became its own source")
		}
		for _, changed := range [][]byte{makeWire(name, batch, "", false, 22000), makeWire(name, batch, "", true, 50), makeWire(name, strings.Replace(batch, "detail", "updated", 1), "", true, 22000)} {
			if got, n, err := v.Render(ctx, changed); err != nil || n != 0 || !bytes.Equal(got, changed) {
				t.Fatal("replayed across a changed result or protected boundary")
			}
		}
		for _, key := range []string{"ref", "original_ref"} {
			const cited = "fp_AAAAAAAAAAAAAAAAAAAAAA"
			hit := `"ref":"` + cited + `"`
			if key == "original_ref" {
				hit = `"ref":"detail","original_ref":"` + cited + `"`
			}
			body := makeWire(name, strings.Replace(batch, `"ref":"detail"`, hit, 1), "", true, 22000)
			p.Memory = &ompwire.Memory{Kinds: ompwire.Open, Evidence: map[string]ompwire.NoteKinds{cited: ompwire.Open}}
			protected, err := Prepare(ctx, store, "scope", 0, body, p, true)
			if err != nil {
				t.Fatal(err)
			}
			if got, count, err := protected.Render(ctx, body); err != nil || count != 0 || !bytes.Equal(got, body) {
				t.Fatalf("removed a cited secondary hit via %s", key)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	store, err := archive.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, tc := range []struct {
		label, tool, text, flags string
		enabled                  bool
		exclude                  []string
	}{
		{"disabled", name, batch, "", false, nil},
		{"excluded", name, batch, "", true, []string{"foldport_search*"}},
		{"failed", name, batch, `,"is_error":true`, true, nil},
		{"partial", name, strings.Replace(batch, `"truncated":true`, `"error":"timeout"`, 1), "", true, nil},
		{"mismatched", name, `{"results":[{"hits":` + hits + `}]}`, "", true, nil},
		{"unknown", name, strings.Replace(batch, `"kind":"tool"`, `"kind":"tool","extra":"record"`, 1), "", true, nil},
		{"recovery", "foldport_retrieve_batch", batch, "", true, nil},
		{"unrelated", "mcp__other__foldport_search_batch", batch, "", true, nil},
	} {
		p := DefaultPolicy()
		p.CompactSearchHistory = tc.enabled
		p.ExcludeTools = tc.exclude
		b := makeWire(tc.tool, tc.text, tc.flags, true, 22000)
		v, err := Prepare(ctx, store, tc.label, 0, b, p, true)
		if err != nil {
			t.Fatal(err)
		}
		if got, n, err := v.Render(ctx, b); err != nil || n != 0 || !bytes.Equal(got, b) {
			t.Fatalf("changed %s response", tc.label)
		}
	}
}
