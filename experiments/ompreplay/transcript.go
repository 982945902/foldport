package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
)

// Walk backwards in fixed windows until reaching the selected branch's
// compaction. Retain only message offsets within a bounded JSONL tail.
const (
	maxLine = 2 << 20
	maxTail = 8 << 20
)

type entry struct {
	ID, ParentID, Type, FirstKeptEntryID string
	offset                               int64
	size                                 int
}

type selection struct {
	Rows            int  `json:"scanned_rows"`
	Compacted       bool `json:"compacted"`
	BranchMessages  int  `json:"branch_messages_since_first_kept"`
	OutsideTail     int  `json:"messages_outside_tail"`
	BeforeFirstUser int  `json:"messages_before_first_user"`
	OtherMessages   int  `json:"other_messages"`
	ExcludedParts   int  `json:"non_text_assistant_parts"`
	ExcludedPairs   int  `json:"non_text_tool_pairs"`
	Users           int  `json:"users"`
	Calls           int  `json:"calls"`
	ToolErrors      int  `json:"tool_errors"`
}

func branch(f *os.File, leaf string, s *selection) ([]entry, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, errors.New("cannot determine transcript size")
	}
	var tail []entry
	var first string
	remaining := maxTail
	buf := make([]byte, maxLine+1)
	var window []byte
	for end := info.Size(); end > 0; {
		// Retain the newline in the span, but search before it. Refill
		// from the current record's end if its start crosses a window.
		i := bytes.LastIndexByte(bytes.TrimSuffix(window, []byte{'\n'}), '\n') + 1
		if i == 0 && int64(len(window)) < end {
			window = buf[:min(end, int64(len(buf)))]
			if _, err := f.ReadAt(window, end-int64(len(window))); err != nil {
				return nil, errors.New("cannot read transcript window")
			}
			i = bytes.LastIndexByte(bytes.TrimSuffix(window, []byte{'\n'}), '\n') + 1
		}
		if len(window)-i > maxLine {
			return nil, errors.New("oversized JSONL line")
		}
		s.Rows++
		var e entry
		if json.Unmarshal(window[i:], &e) != nil || e.Type == "" {
			return nil, errors.New("invalid transcript entry")
		}
		e.size = len(window) - i
		end -= int64(e.size)
		e.offset, window = end, window[:i]
		if e.ID == "" || e.Type == "session" || leaf != "" && e.ID != leaf {
			continue
		}
		leaf = ""
		if e.Type == "reset_boundary" {
			break
		}
		if e.Type == "compaction" && !s.Compacted {
			s.Compacted, first = true, e.FirstKeptEntryID
			if first == "" {
				break
			}
		}
		if e.Type == "message" {
			s.BranchMessages++
			remaining -= e.size
			if remaining >= 0 && len(tail) < 2048 {
				tail = append(tail, e)
			} else {
				s.OutsideTail++
			}
		}
		if e.ID == first {
			first = ""
			break
		}
		leaf = e.ParentID
		if leaf == "" {
			break
		}
	}
	if leaf != "" {
		return nil, errors.New("missing selected entry or parent")
	}
	if first != "" {
		return nil, errors.New("compaction boundary missing from branch")
	}
	slices.Reverse(tail)
	return tail, nil
}

type part struct {
	Type, ID, Name, Text string
	Arguments            json.RawMessage
}

type item struct {
	Type      string  `json:"type,omitempty"`
	Role      string  `json:"role,omitempty"`
	Content   string  `json:"content,omitempty"`
	CallID    string  `json:"call_id,omitempty"`
	Name      string  `json:"name,omitempty"`
	Arguments string  `json:"arguments,omitempty"`
	Output    *string `json:"output,omitempty"`
	IsError   bool    `json:"is_error,omitempty"`
}

func readItems(path, leaf string, s *selection) ([]item, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open transcript")
	}
	defer f.Close()
	tail, err := branch(f, leaf, s)
	if err != nil {
		return nil, err
	}
	var items []item
	pending := make(map[string]int)
	var buf []byte
	for _, e := range tail {
		var row struct {
			Message struct {
				Role, ToolCallID, ToolName string
				Content                    json.RawMessage
				IsError                    bool
			}
		}
		if cap(buf) < e.size {
			buf = make([]byte, e.size)
		}
		if _, err := f.ReadAt(buf[:e.size], e.offset); err != nil || json.Unmarshal(buf[:e.size], &row) != nil {
			return nil, errors.New("cannot read selected message")
		}
		m := row.Message
		if s.Users == 0 && m.Role != "user" {
			s.BeforeFirstUser++
			continue
		}
		if m.Role != "user" && m.Role != "assistant" && m.Role != "toolResult" {
			s.OtherMessages++
			continue
		}
		var parts []part
		if len(m.Content) > 0 && m.Content[0] == '"' {
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				return nil, errors.New("invalid message string")
			}
			parts = []part{{Type: "text", Text: text}}
		} else if json.Unmarshal(m.Content, &parts) != nil {
			return nil, errors.New("invalid message parts")
		}
		if m.Role == "assistant" {
			for _, p := range parts {
				switch p.Type {
				case "toolCall":
					if _, exists := pending[p.ID]; exists || p.ID == "" || p.Name == "" || len(p.Arguments) == 0 {
						return nil, errors.New("invalid tool call")
					}
					pending[p.ID] = len(items)
					items = append(items, item{Type: "function_call", CallID: p.ID, Name: p.Name, Arguments: string(p.Arguments)})
				case "text":
					if p.Text != "" {
						items = append(items, item{Role: m.Role, Content: p.Text})
					}
				default:
					s.ExcludedParts++
				}
			}
			continue
		}
		var texts []string
		for _, p := range parts {
			if p.Type == "text" {
				texts = append(texts, p.Text)
			}
		}
		text := strings.Join(texts, "\n")
		if m.Role == "user" {
			if len(texts) != len(parts) || text == "" || len(pending) != 0 {
				return nil, errors.New("non-text, empty or interrupted user turn")
			}
			items = append(items, item{Role: m.Role, Content: text})
			s.Users++
			continue
		}
		idx, ok := pending[m.ToolCallID]
		if !ok || items[idx].Name != m.ToolName {
			return nil, errors.New("unmatched tool result")
		}
		delete(pending, m.ToolCallID)
		if len(texts) != len(parts) {
			items[idx] = item{}
			s.ExcludedPairs++
			continue
		}
		items = append(items, item{Type: "function_call_output", CallID: m.ToolCallID, Output: &text, IsError: m.IsError})
		s.Calls++
		if m.IsError {
			s.ToolErrors++
		}
	}
	if s.Users == 0 || len(pending) != 0 {
		return nil, errors.New("tail has no user or contains unfinished calls")
	}
	return slices.DeleteFunc(items, func(x item) bool { return x == (item{}) }), nil
}
