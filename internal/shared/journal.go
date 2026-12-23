package shared

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"foldport/internal/ompwire"
	"golang.org/x/sys/unix"
)

type Entry struct {
	ID     string `json:"id"`
	Parent string `json:"parent,omitempty"`
	Role   string `json:"role"`
	Text   string `json:"text"`
}

type Span struct {
	Boundary string
	Start    string
	End      string
	Entries  []Entry
}

const (
	maxSpanItems = 512
	maxSpanBytes = 4 << 20
)

type journalNode struct {
	kind, parent string
	offset       int64
	length       int
}

// ReadSpan projects an explicitly selected inclusive range on one native
// parent path. Metadata is indexed first so unselected payloads never enter
// the returned span, including compaction summaries and custom records.
func ReadSpan(ctx context.Context, dir, owner, start, end string) (Span, error) {
	if !ompwire.ValidEntryID(owner) || !ompwire.ValidEntryID(start) || !ompwire.ValidEntryID(end) {
		return Span{}, errors.New("invalid OMP session or span entry ID")
	}
	f, err := openSessionJournal(ctx, dir, owner)
	if err != nil {
		return Span{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Span{}, err
	}
	nodes, err := indexJournal(ctx, f, info.Size(), owner)
	if err != nil {
		return Span{}, err
	}
	span := Span{Start: start, End: end}
	var selected []string
	found := false
	for id := end; id != ""; {
		if err := ctx.Err(); err != nil {
			return Span{}, err
		}
		n, ok := nodes[id]
		if !ok {
			return Span{}, errors.New("unknown OMP entry on span parent path")
		}
		if !found {
			selected = append(selected, id)
			found = id == start
		}
		if n.kind == "compaction" || n.kind == "reset_boundary" {
			span.Boundary = id
			break
		}
		if n.parent != "" {
			parent, ok := nodes[n.parent]
			if !ok || parent.offset >= n.offset {
				return Span{}, errors.New("incomplete or cyclic OMP parent path")
			}
		}
		id = n.parent
	}
	if !found {
		return Span{}, errors.New("OMP start entry is outside the end entry's branch or compact epoch")
	}

	// Include framing in the byte bound so the public entries can be encoded
	// as JSON without exceeding the advertised limit.
	size := 2
	for i := len(selected) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return Span{}, err
		}
		id := selected[i]
		n := nodes[id]
		if n.kind != "message" {
			continue
		}
		line := make([]byte, n.length)
		if _, err := f.ReadAt(line, n.offset); err != nil {
			return Span{}, err
		}
		entry, visible, err := projectJournalMessage(line, id, n.parent)
		if err != nil {
			return Span{}, err
		}
		if !visible {
			continue
		}
		if len(span.Entries) >= maxSpanItems || len(entry.Text) > maxSpanBytes {
			return Span{}, errors.New("OMP span exceeds public item or byte limit")
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			return Span{}, err
		}
		if len(span.Entries) != 0 {
			size++
		}
		size += len(encoded)
		if size > maxSpanBytes {
			return Span{}, errors.New("OMP span exceeds public byte limit")
		}
		span.Entries = append(span.Entries, entry)
	}
	if len(span.Entries) == 0 {
		return Span{}, errors.New("OMP span contains no public entries")
	}
	after, err := f.Stat()
	if err != nil {
		return Span{}, err
	}
	if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return Span{}, errors.New("OMP journal changed while reading span")
	}
	return span, nil
}

// Open relative to already opened directories. O_NOFOLLOW on each component
// inside the configured root prevents concurrent path replacement by symlinks.
func openSessionJournal(ctx context.Context, dir, owner string) (*os.File, error) {
	if dir == "" {
		return nil, errors.New("OMP sessions directory is not configured")
	}
	fd, err := unix.Open(filepath.Clean(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	root := os.NewFile(uintptr(fd), dir)
	defer root.Close()
	projects, err := root.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	suffix := "_" + owner + ".jsonl"
	var journal *os.File
	defer func() {
		if journal != nil {
			journal.Close()
		}
	}()
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !project.IsDir() {
			continue
		}
		projectFD, err := unix.Openat(fd, project.Name(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		folder := os.NewFile(uintptr(projectFD), project.Name())
		files, err := folder.ReadDir(-1)
		if err != nil {
			folder.Close()
			return nil, err
		}
		for _, file := range files {
			if !strings.HasSuffix(file.Name(), suffix) {
				continue
			}
			if journal != nil || !file.Type().IsRegular() {
				folder.Close()
				return nil, errors.New("ambiguous or non-regular OMP journal")
			}
			fileFD, err := unix.Openat(projectFD, file.Name(), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				folder.Close()
				return nil, err
			}
			journal = os.NewFile(uintptr(fileFD), file.Name())
			info, err := journal.Stat()
			if err != nil || !info.Mode().IsRegular() {
				folder.Close()
				return nil, errors.New("OMP journal is not a regular file")
			}
		}
		folder.Close()
	}
	if journal == nil {
		return nil, errors.New("OMP session journal not found")
	}
	opened := journal
	journal = nil
	return opened, nil
}

func indexJournal(ctx context.Context, f *os.File, size int64, owner string) (map[string]journalNode, error) {
	r := bufio.NewReader(io.NewSectionReader(f, 0, size))
	nodes := make(map[string]journalNode)
	var offset int64
	header, title := false, false
	for offset < size {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := r.ReadBytes('\n')
		if err != nil || !utf8.Valid(line) {
			return nil, errors.New("incomplete or invalid OMP journal record")
		}
		var record struct{ Type, ID, ParentID string }
		if json.Unmarshal(line, &record) != nil {
			return nil, errors.New("invalid OMP journal record")
		}
		switch record.Type {
		case "title":
			if header || title || record.ID != "" || record.ParentID != "" {
				return nil, errors.New("invalid OMP title header")
			}
			title = true
		case "session":
			if header || record.ID != owner || record.ParentID != "" {
				return nil, errors.New("ambiguous or mismatched OMP session header")
			}
			header = true
		default:
			if !header || record.Type == "" || !ompwire.ValidEntryID(record.ID) || record.ParentID != "" && !ompwire.ValidEntryID(record.ParentID) || record.ID == owner {
				return nil, errors.New("invalid OMP journal entry or missing header")
			}
			if _, exists := nodes[record.ID]; exists {
				return nil, errors.New("ambiguous OMP entry ID")
			}
			nodes[record.ID] = journalNode{kind: record.Type, parent: record.ParentID, offset: offset, length: len(line)}
		}
		offset += int64(len(line))
	}
	if !header {
		return nil, errors.New("missing OMP session header")
	}
	return nodes, nil
}

type journalVisibility struct {
	Hidden     bool
	Display    *bool
	CustomType string
}

func (v journalVisibility) hidden() bool {
	return v.Hidden || v.Display != nil && !*v.Display || v.CustomType != ""
}

func projectJournalMessage(line []byte, id, parent string) (Entry, bool, error) {
	var record struct {
		journalVisibility
		Message struct {
			journalVisibility
			Role, Attribution, ToolCallID string
			Synthetic, UserInitiated      bool
			Content                       json.RawMessage
		}
	}
	if json.Unmarshal(line, &record) != nil {
		return Entry{}, false, errors.New("invalid OMP message entry")
	}
	m := record.Message
	if record.hidden() || m.hidden() || m.Role == "user" && (m.Attribution == "agent" || m.Synthetic && !m.UserInitiated) {
		return Entry{}, false, nil
	}
	switch m.Role {
	case "user", "assistant", "toolResult":
	case "":
		return Entry{}, false, errors.New("missing OMP message role")
	default:
		return Entry{}, false, nil
	}
	var parts []string
	if len(m.Content) == 0 || bytes.Equal(m.Content, []byte("null")) {
		return Entry{}, false, errors.New("missing OMP message content")
	}
	if m.Content[0] == '"' {
		var text string
		if json.Unmarshal(m.Content, &text) != nil {
			return Entry{}, false, errors.New("invalid OMP message text")
		}
		if m.Role != "toolResult" {
			text = publicMessageText(text)
		}
		parts = append(parts, text)
	} else {
		var blocks []struct {
			journalVisibility
			Type, Text, ID, Name string
			Arguments            json.RawMessage
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			return Entry{}, false, errors.New("invalid OMP message blocks")
		}
		for _, block := range blocks {
			if block.hidden() {
				continue
			}
			switch block.Type {
			case "text":
				text := block.Text
				if m.Role != "toolResult" {
					text = publicMessageText(text)
				}
				if text != "" || m.Role == "toolResult" {
					parts = append(parts, text)
				}
			case "toolCall":
				if m.Role != "assistant" {
					continue
				}
				if block.ID == "" || block.Name == "" || len(block.Arguments) == 0 {
					return Entry{}, false, errors.New("incomplete OMP tool call")
				}
				parts = append(parts, fmt.Sprintf("Tool call %s %s\n%s", block.ID, block.Name, block.Arguments))
			}
		}
	}
	text := strings.Join(parts, "\n")
	if m.Role == "toolResult" {
		if m.ToolCallID == "" {
			return Entry{}, false, errors.New("missing OMP tool result call ID")
		}
		text = "Tool result " + m.ToolCallID + "\n" + text
	}
	return Entry{ID: id, Parent: parent, Role: m.Role, Text: text}, text != "", nil
}

// Native agent-attributed user messages and custom messages are excluded by
// provenance. Also remove reserved host instructions embedded in public text.
// Tool outputs are evidence; their literal text is retained unchanged.
func publicMessageText(text string) string {
	for _, marker := range []string{"[Foldport branch notes]", "[Foldport compact handoff]", "[Foldport history fold: "} {
		if strings.HasPrefix(strings.TrimSpace(text), marker) {
			return ""
		}
	}
	for _, tag := range []string{"system-reminder", "system-notice", "kata_todo"} {
		opening, closing := "<"+tag, "</"+tag+">"
		for {
			start := strings.Index(text, opening)
			if start < 0 {
				break
			}
			end := strings.Index(text[start:], closing)
			if end < 0 {
				text = text[:start]
				break
			}
			text = text[:start] + text[start+end+len(closing):]
		}
	}
	return text
}
