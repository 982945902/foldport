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

func TestMemoryKeepsFirstViewAndRestrictsConsumedResults(t *testing.T) {
	ctx := context.Background()
	store, err := archive.Open(filepath.Join(t.TempDir(), "memory.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var log strings.Builder
	for i := range 90 {
		fmt.Fprintf(&log, "=== RUN   TestRunner/%d\n--- PASS: TestRunner/%d (0.01s)\n", i, i)
	}
	log.WriteString("PASS\nok\trunner\t0.9s\n")
	pair := func(id, name, args, output string) string {
		return fmt.Sprintf(`,{"type":"function_call","call_id":%q,"name":%q,"arguments":%q},{"type":"function_call_output","call_id":%q,"output":%q}`, id, name, args, id, output)
	}
	wire := func(items string) []byte {
		return []byte(`{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":[{"role":"user","content":"run"}` + items + `]}`)
	}
	const args = `{"command":"go test -v ./runner"}`
	run := pair("old", "bash", args, log.String())
	tail := `,{"role":"user","content":"compare"}` + pair("active", "read", `{}`, strings.Repeat("recent ", 3500))
	p := DefaultPolicy()
	project := func(body []byte) ([]byte, Views) {
		t.Helper()
		v, err := Prepare(ctx, store, "session", 0, body, p, true)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := v.Render(ctx, body)
		if err != nil || !json.Valid(out) {
			t.Fatalf("invalid projection: %v", err)
		}
		return out, v
	}
	_, first := project(wire(run))
	ref := first.byID["old"].ref
	if ref == "" {
		t.Fatal("expected a recoverable runner excerpt")
	}
	original := wire(run + tail)
	normal, _ := project(original)
	p.Memory = &ompwire.Memory{Kinds: ompwire.Consumed, Evidence: map[string]ompwire.NoteKinds{ref: ompwire.Consumed}}
	short, v := project(original)
	if len(short) >= len(normal) || !bytes.Contains(short, []byte(ref)) || !bytes.Contains(short, []byte(tail)) || !sameEntry(ctx, store, "session", ref, archive.Original{Kind: "tool", Text: log.String()}) {
		t.Fatal("consumed log did not shorten with intact evidence and active tail")
	}
	t.Logf("old runner bytes including envelope: full=%d excerpt=%d consumed=%d", len(original)-len(tail), len(normal)-len(tail), len(short)-len(tail))
	if active, _, err := v.Render(ctx, wire(run)); err != nil || bytes.Contains(active, []byte("Already analyzed")) || !bytes.Contains(active, []byte("TestRunner/54")) {
		t.Fatal("consumed decision outlived the tail that authorized it")
	}
	p.Memory.Evidence[ref] |= ompwire.Open
	if full, v := project(original); !bytes.Equal(full, original) || v.ToolSavings[2] != 0 {
		t.Fatal("open evidence must override consumption for this turn")
	}
	p.Memory = nil
	if restored, _ := project(original); !bytes.Equal(normal, restored) {
		t.Fatal("a reversible override changed the persisted first view")
	}
	text := strings.Repeat("src/reader.go:47: final result\n", 100)
	entry := archive.Original{Kind: "tool", Text: text}
	ref, err = archive.OriginalRefs(ctx, "session")(entry)
	if err != nil {
		t.Fatal(err)
	}
	p.Memory = &ompwire.Memory{Kinds: ompwire.Consumed, Evidence: map[string]ompwire.NoteKinds{ref: ompwire.Consumed}}
	match := wire(pair("scan", "grep", `{}`, text) + tail)
	if got, _ := project(match); !bytes.Equal(got, match) {
		t.Fatal("computed ref authorized an unarchived result")
	}
	if _, err := store.PutBatch(ctx, "session", []archive.Original{entry}, 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := project(match); !bytes.Contains(got, []byte(ref)) || bytes.Contains(got, []byte("final result")) {
		t.Fatal("exact old result did not use its archived original")
	}
	for _, excluded := range []string{pair("scan", "read", `{}`, text), pair("scan", "grep", `{}`, text+"!"), pair("scan", "foldport_retrieve", `{}`, text)} {
		body := wire(excluded + tail)
		if out, _ := project(body); !bytes.Equal(out, body) {
			t.Fatal("changed a read, recovery or mismatched output")
		}
	}
}
