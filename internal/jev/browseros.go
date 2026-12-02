package jev

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"foldport/internal/toolresult"
)

const (
	browserRunName  = "mcp__browseros_neo_run"
	browserRunProof = "browseros1"
)

func isBrowserRun(tool, args string) bool {
	tool = strings.TrimPrefix(tool, "functions.")
	return tool == browserRunName ||
		(toolresult.IsShell(tool) || tool == "eval" || tool == "mcp__omp__eval") && strings.Contains(args, browserRunName)
}

// OMP joins the MCP text and its fenced structuredContent into one result.
// Remove only the human-readable return echo, leaving the structured copy,
// diagnostics, continuation handles and any surrounding wrapper text intact.
func browserRunExcerpt(text string, overhead int) string {
	const echoPrefix = "\nreturn: "
	before, rest, found := strings.Cut(text, echoPrefix)
	if !found {
		return ""
	}
	preview, fenced, found := strings.Cut(rest, "\n```json\n")
	if !found {
		return ""
	}
	structured, after, found := strings.Cut(fenced, "\n```")
	if !found || after != "" && !strings.HasPrefix(after, "\n") {
		return ""
	}
	decoder := json.NewDecoder(strings.NewReader(preview))
	var echo json.RawMessage
	if decoder.Decode(&echo) != nil {
		return ""
	}
	end := int(decoder.InputOffset())
	middle := preview[end:]
	if end+len(echoPrefix) <= overhead || !strings.HasPrefix(middle, "\n") || strings.Contains(middle, echoPrefix) {
		return ""
	}
	envelope, unique := (span{data: []byte(structured)}).object()
	value, present := envelope["value"]
	if !unique || !bytes.Equal(envelope["ok"].data, []byte("true")) || envelope.set("error") || !present || len(envelope["logs"].data) == 0 {
		return ""
	}
	session := envelope.text("session")
	if session == "" || strings.ContainsAny(session, " \t\r\n[]") {
		return ""
	}
	marker := "\n[browseros-neo session: " + session
	if !strings.Contains(middle, marker+"]") && !strings.Contains(middle, marker+". ") {
		return ""
	}
	if !sameBrowserJSON(span{data: echo}, value, 64) {
		return ""
	}
	return before + rest[end:]
}

// The CLI and MCP JSON formatters can use different key order and escaping.
// Compare exact numbers and array order. Conflicting keys or excessive nesting
// in differing encodings leave the receipt inline.
func sameBrowserJSON(a, b span, depth int) bool {
	if bytes.Equal(a.data, b.data) {
		return true
	}
	if depth == 0 || len(a.data) == 0 || len(b.data) == 0 || a.data[0] != b.data[0] {
		return false
	}
	matches := true
	switch a.data[0] {
	case '{':
		fields, unique := a.object()
		if !unique {
			return false
		}
		return b.children('{', func(key string, value span) {
			if !matches {
				return
			}
			other, exists := fields[key]
			matches = exists && !strings.ContainsRune(key, utf8.RuneError) && sameBrowserJSON(other, value, depth-1)
			delete(fields, key)
		}) && matches && len(fields) == 0
	case '[':
		var items []span
		if !a.children('[', func(_ string, item span) { items = append(items, item) }) {
			return false
		}
		return b.children('[', func(_ string, item span) {
			if matches {
				matches = len(items) > 0 && sameBrowserJSON(items[0], item, depth-1)
				if matches {
					items = items[1:]
				}
			}
		}) && matches && len(items) == 0
	case '"':
		left, leftOK := a.str()
		right, rightOK := b.str()
		return leftOK && rightOK && left == right && restorable(left, a.data) && restorable(right, b.data)
	}
	return false
}
