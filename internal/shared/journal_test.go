package shared

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeJournal(t *testing.T, data string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, "date_owner.jsonl")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

func TestReadSpanPublicBranch(t *testing.T) {
	dir, _ := writeJournal(t, `{"type":"title","title":"Private title"}
{"type":"session","id":"owner","cwd":"/private"}
{"type":"message","id":"u","parentId":null,"message":{"role":"user","content":"question"}}
{"type":"message","id":"sibling","parentId":"u","message":{"role":"assistant","content":"sibling payload"}}
{"type":"message","id":"a","parentId":"u","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private reasoning"},{"type":"text","text":"I'll inspect"},{"type":"toolCall","id":"call|fc","name":"bash","arguments":{"command":"pwd"}}]}}
{"type":"custom","id":"custom","parentId":"a","data":{"private":"secret"}}
{"type":"message","id":"r","parentId":"custom","message":{"role":"toolResult","toolCallId":"call|fc","content":[{"type":"text","text":"  /work\n\n"},{"type":"image","data":"private image"},{"type":"text","text":"second\r\nline\t  "}]}}
{"type":"message","id":"tip","parentId":"r","message":{"role":"assistant","content":[{"type":"text","text":"answer"}]}}
{"type":"message","id":"later","parentId":"tip","message":{"role":"user","content":"out of range"}}
`)
	got, err := ReadSpan(context.Background(), dir, "owner", "u", "tip")
	if err != nil {
		t.Fatal(err)
	}
	want := Span{Start: "u", End: "tip", Entries: []Entry{
		{ID: "u", Role: "user", Text: "question"},
		{ID: "a", Parent: "u", Role: "assistant", Text: "I'll inspect\nTool call call|fc bash\n{\"command\":\"pwd\"}"},
		{ID: "r", Parent: "custom", Role: "toolResult", Text: "Tool result call|fc\n  /work\n\n\nsecond\r\nline\t  "},
		{ID: "tip", Parent: "r", Role: "assistant", Text: "answer"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for _, endpoints := range [][2]string{{"sibling", "tip"}, {"tip", "a"}, {"missing", "tip"}, {"a", "missing"}, {"", "tip"}, {"u", ""}} {
		if _, err := ReadSpan(context.Background(), dir, "owner", endpoints[0], endpoints[1]); err == nil {
			t.Errorf("accepted invalid span %q", endpoints)
		}
	}
	got, err = ReadSpan(context.Background(), dir, "owner", "r", "r")
	if err != nil || len(got.Entries) != 1 || got.Entries[0] != want.Entries[2] {
		t.Fatalf("single-entry span: %#v, %v", got, err)
	}
}

func TestReadSpanCompactEpochs(t *testing.T) {
	dir, _ := writeJournal(t, `{"type":"session","id":"owner"}
{"type":"message","id":"old","message":{"role":"user","content":"old"}}
{"type":"compaction","id":"compact","parentId":"old","summary":"private summary"}
{"type":"message","id":"middle","parentId":"compact","message":{"role":"user","content":"middle"}}
{"type":"message","id":"other","parentId":"old","message":{"role":"assistant","content":"other branch"}}
{"type":"reset_boundary","id":"reset","parentId":"middle","summary":"private reset summary"}
{"type":"message","id":"new","parentId":"reset","message":{"role":"user","content":"new"}}
`)
	for _, tc := range []struct{ start, end, boundary, text string }{
		{"old", "old", "", "old"}, {"compact", "middle", "compact", "middle"}, {"middle", "middle", "compact", "middle"},
		{"other", "other", "", "other branch"}, {"reset", "new", "reset", "new"},
	} {
		got, err := ReadSpan(context.Background(), dir, "owner", tc.start, tc.end)
		if err != nil || got.Boundary != tc.boundary || len(got.Entries) != 1 || got.Entries[0].Text != tc.text {
			t.Errorf("span %s-%s: %#v, %v", tc.start, tc.end, got, err)
		}
	}
	for _, endpoints := range [][2]string{{"old", "middle"}, {"middle", "new"}, {"compact", "new"}, {"other", "middle"}} {
		if _, err := ReadSpan(context.Background(), dir, "owner", endpoints[0], endpoints[1]); err == nil {
			t.Errorf("accepted cross-boundary span %q", endpoints)
		}
	}
}

func TestReadSpanHiddenContent(t *testing.T) {
	dir, _ := writeJournal(t, `{"type":"session","id":"owner"}
{"type":"message","id":"u","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>private reminder</system-reminder>question"}]}}
{"type":"message","id":"sys","parentId":"u","message":{"role":"system","content":"private system"}}
{"type":"message","id":"dev","parentId":"sys","message":{"role":"developer","content":"private developer"}}
{"type":"message","id":"agent","parentId":"dev","message":{"role":"user","attribution":"agent","content":"private agent turn"}}
{"type":"message","id":"synthetic","parentId":"agent","message":{"role":"user","synthetic":true,"content":"private synthetic turn"}}
{"type":"message","id":"custom","parentId":"synthetic","message":{"role":"user","customType":"jev-harness","content":"private overlay"}}
{"type":"custom_message","id":"injected","parentId":"custom","content":"private injected entry"}
{"type":"message","id":"hidden","parentId":"injected","message":{"role":"user","display":false,"content":"private hidden"}}
{"type":"message","id":"thinking","parentId":"hidden","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private thinking"}]}}
{"type":"message","id":"images","parentId":"thinking","message":{"role":"user","content":[{"type":"image","data":"private image"}]}}
{"type":"message","id":"tool","parentId":"images","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"read","arguments":{"path":"file"}}]}}
{"type":"message","id":"answer","parentId":"tool","message":{"role":"assistant","content":[{"type":"text","hidden":true,"text":"private block"},{"type":"text","text":"answer"}]}}
`)
	got, err := ReadSpan(context.Background(), dir, "owner", "u", "answer")
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{ID: "u", Role: "user", Text: "question"},
		{ID: "tool", Parent: "images", Role: "assistant", Text: "Tool call call read\n{\"path\":\"file\"}"},
		{ID: "answer", Parent: "tool", Role: "assistant", Text: "answer"},
	}
	if !reflect.DeepEqual(got.Entries, want) {
		t.Fatalf("projected hidden content: %#v", got.Entries)
	}
}

func TestReadSpanInvalidJournal(t *testing.T) {
	const header = "{\"type\":\"session\",\"id\":\"owner\"}\n"
	const message = "{\"type\":\"message\",\"id\":\"a\",\"message\":{\"role\":\"user\",\"content\":\"text\"}}\n"
	for name, data := range map[string]string{
		"missing header":      message,
		"wrong header":        strings.Replace(header, "owner", "other", 1) + message,
		"duplicate header":    header + message + header,
		"duplicate ID":        header + message + message,
		"incomplete tail":     header + message + "{\"type\":\"message\"",
		"unterminated record": header + strings.TrimSuffix(message, "\n"),
		"missing parent":      header + strings.Replace(message, `"id":"a"`, `"id":"a","parentId":"missing"`, 1),
		"cyclic parent":       header + strings.Replace(message, `"id":"a"`, `"id":"a","parentId":"a"`, 1),
		"invalid entry ID":    header + message + strings.Replace(message, `"id":"a"`, `"id":"../evil"`, 1),
		"missing message":     header + `{"type":"message","id":"a"}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := writeJournal(t, data)
			if _, err := ReadSpan(context.Background(), dir, "owner", "a", "a"); err == nil {
				t.Fatal("accepted invalid journal")
			}
		})
	}
}

func TestReadSpanJournalDiscovery(t *testing.T) {
	const data = `{"type":"session","id":"owner"}
{"type":"message","id":"a","message":{"role":"user","content":"text"}}
`
	t.Run("duplicate filenames", func(t *testing.T) {
		dir, path := writeJournal(t, data)
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), "other_owner.jsonl"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSpan(context.Background(), dir, "owner", "a", "a"); err == nil {
			t.Fatal("accepted duplicate journals")
		}
	})
	t.Run("symlink file", func(t *testing.T) {
		dir, path := writeJournal(t, data)
		target := filepath.Join(t.TempDir(), "journal.jsonl")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSpan(context.Background(), dir, "owner", "a", "a"); err == nil {
			t.Fatal("accepted symlink journal")
		}
	})
	t.Run("symlink project", func(t *testing.T) {
		dir, path := writeJournal(t, data)
		project := filepath.Dir(path)
		target := filepath.Join(t.TempDir(), "project")
		if err := os.Rename(project, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, project); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSpan(context.Background(), dir, "owner", "a", "a"); err == nil {
			t.Fatal("accepted symlink project")
		}
	})
	t.Run("symlink root", func(t *testing.T) {
		dir, _ := writeJournal(t, data)
		link := filepath.Join(t.TempDir(), "sessions")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSpan(context.Background(), link, "owner", "a", "a"); err == nil {
			t.Fatal("accepted symlink sessions directory")
		}
	})
	dir, _ := writeJournal(t, data)
	for _, owner := range []string{"", "../owner", "project/owner", "owner.jsonl", `a\b`} {
		if _, err := ReadSpan(context.Background(), dir, owner, "a", "a"); err == nil {
			t.Errorf("accepted invalid owner %q", owner)
		}
	}
}

func TestReadSpanLimits(t *testing.T) {
	const header = "{\"type\":\"session\",\"id\":\"owner\"}\n"
	t.Run("public count", func(t *testing.T) {
		var journal strings.Builder
		journal.WriteString(header)
		parent := ""
		for i := 0; i <= maxSpanItems; i++ {
			id := fmt.Sprintf("entry%d", i)
			fmt.Fprintf(&journal, `{"type":"message","id":%q,"parentId":%q,"message":{"role":"user","content":"text"}}`+"\n", id, parent)
			parent = id
		}
		dir, _ := writeJournal(t, journal.String())
		got, err := ReadSpan(context.Background(), dir, "owner", "entry0", fmt.Sprintf("entry%d", maxSpanItems-1))
		if err != nil || len(got.Entries) != maxSpanItems {
			t.Fatalf("at count limit: %d, %v", len(got.Entries), err)
		}
		got, err = ReadSpan(context.Background(), dir, "owner", "entry0", parent)
		if err == nil || len(got.Entries) != 0 {
			t.Fatal("oversized span was accepted or truncated")
		}
	})
	t.Run("public bytes", func(t *testing.T) {
		data := header + fmt.Sprintf(`{"type":"message","id":"large","message":{"role":"toolResult","toolCallId":"call","content":[{"type":"text","text":%q}]}}`+"\n", strings.Repeat("x", maxSpanBytes))
		dir, _ := writeJournal(t, data)
		got, err := ReadSpan(context.Background(), dir, "owner", "large", "large")
		if err == nil || len(got.Entries) != 0 {
			t.Fatal("oversized span was accepted or truncated")
		}
	})
	t.Run("hidden bytes and count", func(t *testing.T) {
		var journal strings.Builder
		journal.WriteString(header)
		parent := ""
		for i := 0; i <= maxSpanItems; i++ {
			id := fmt.Sprintf("entry%d", i)
			fmt.Fprintf(&journal, `{"type":"custom","id":%q,"parentId":%q}`+"\n", id, parent)
			parent = id
		}
		fmt.Fprintf(&journal, `{"type":"custom","id":"payload","parentId":%q,"data":%q}`+"\n", parent, strings.Repeat("x", maxSpanBytes))
		journal.WriteString(`{"type":"message","id":"a","parentId":"payload","message":{"role":"user","content":"text"}}` + "\n")
		dir, _ := writeJournal(t, journal.String())
		got, err := ReadSpan(context.Background(), dir, "owner", "entry0", "a")
		if err != nil || len(got.Entries) != 1 || got.Entries[0].Text != "text" {
			t.Fatalf("hidden entries counted against public limits: %#v, %v", got, err)
		}
	})
}
