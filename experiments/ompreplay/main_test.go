package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func transcript(t *testing.T, rows ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSelectedBranchAndCompact(t *testing.T) {
	path := transcript(t,
		`{"id":"old","type":"message","message":{"role":"user","content":"expired"}}`,
		`{"id":"kept","parentId":"old","type":"message","message":{"role":"user","content":"first"}}`,
		`{"id":"compact","parentId":"kept","type":"compaction","firstKeptEntryId":"kept"}`,
		`{"id":"chosen","parentId":"compact","type":"message","message":{"role":"user","content":"second"}}`,
		`{"id":"other","parentId":"old","type":"message","message":{"role":"user","content":"sibling"}}`,
		`{"id":"broken","parentId":"absent","type":"message","message":{"role":"user","content":"broken"}}`)
	items, err := readItems(path, "chosen", &selection{})
	if err != nil || len(items) != 2 || items[0].Content != "first" || items[1].Content != "second" {
		t.Fatalf("wrong branch or compaction boundary: %v", err)
	}
	if _, err := readItems(path, "", &selection{}); err == nil {
		t.Fatal("accepted missing parent on latest branch")
	}
}

func TestReplayPairedRecovery(t *testing.T) {
	log, _ := json.Marshal(strings.Repeat("step one\nstep two\nstep three\n", 100) + "done")
	code, _ := json.Marshal(strings.Repeat("// script\n", 200))
	path := transcript(t,
		`{"type":"message","id":"u","message":{"role":"user","content":[{"type":"text","text":"review"}]}}`,
		`{"type":"message","id":"a","parentId":"u","message":{"role":"assistant","content":[`+
			`{"type":"toolCall","name":"eval","id":"script","arguments":{"language":"js","code":`+string(code)+`}},`+
			`{"type":"toolCall","name":"bash","id":"failure","arguments":{}},`+
			`{"type":"toolCall","name":"read","id":"image","arguments":{}}]}}`,
		`{"type":"message","id":"r","parentId":"a","message":{"role":"toolResult","toolName":"bash","toolCallId":"failure","isError":true,"content":`+string(log)+`}}`,
		`{"type":"message","id":"s","parentId":"r","message":{"role":"toolResult","toolName":"read","toolCallId":"image","content":[{"type":"image"}]}}`,
		`{"type":"message","id":"t","parentId":"s","message":{"role":"toolResult","toolName":"eval","toolCallId":"script","content":`+string(log)+`}}`,
		`{"type":"message","id":"v","parentId":"t","message":{"role":"user","content":"verify"}}`)
	var r report
	if err := replay(path, "", &r); err != nil {
		t.Fatal(err)
	}
	// Preserve arbitrary text even when repetitive. The projection can
	// shorten this script without making a model decision on its output.
	if r.Users != 2 || r.Calls != 2 || r.ToolErrors != 1 || r.ExcludedPairs != 1 || r.Outputs != 0 || r.Scripts != 1 || r.Recovered != 1 || r.CandidateBytes >= r.RawBytes {
		t.Fatalf("wrong projection: %+v", r)
	}
	if err := replay(path, "s", &report{}); err == nil {
		t.Fatal("accepted incomplete parallel batch")
	}
}
