package jev

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Eval may itself be a source read or an archive lookup. Only consider plain
// data from native calls, never arbitrary shells or similarly named MCP tools.
var evalRead = regexp.MustCompile(`(?i)read|open\s*\(|\b(?:sh|output|fetch|load|cat|bash)\s*\(|archive|foldport|search_context|retrieve|decompress|local://|session://|history://`)

func jsonHistoryTool(name, args string) bool {
	switch name {
	case "glob", "ls", "find", "grep":
		return true
	case "eval", "mcp__omp__eval":
		f, ok := (span{data: []byte(strings.TrimSpace(args))}).object()
		code := f.text("code")
		return ok && code != "" && !evalRead.MatchString(code)
	}
	return false
}

// Refuse diagnostic and source payloads, including escaped field names that
// could hide those markers. Inspect the complete JSON before selecting rows.
var protectedJSON = regexp.MustCompile(`(?i)\\u|\\n|\[Foldport archived|` +
	`fatal|error|fail|panic|traceback|exception|denied|warn|timeout|timed out|aborted|cancell?ed|unavailable|` +
	`"(?:ok|success)":(?:false|0|"false")|"(?:exit_?code|returncode)":"?-?[1-9]|` +
	`"(?:source|snippet|content|file_text|original_ref|next_call|ref)":`)

// Track the first two occurrences of each low-cardinality value and the
// extrema of numeric columns or string lengths. Do not index high-entropy
// columns (typically names and IDs) once they exceed the category budget.
type jsonColumn struct {
	values    map[string][]int
	min, max  float64
	low, high int
}

func scalarKind(raw []byte) byte {
	switch raw[0] {
	case 't', 'f':
		return 'b'
	case '"', 'n', '{', '[':
		return raw[0]
	}
	return '#'
}

func (c *jsonColumn) observe(i int, raw []byte) bool {
	if c.values != nil {
		if rows := c.values[string(raw)]; len(rows) < 2 {
			c.values[string(raw)] = append(rows, i)
			if len(c.values) > 12 {
				c.values = nil
			}
		}
	}
	var n float64
	switch raw[0] {
	case '"':
		n = float64(len(raw))
	case 't', 'f', 'n':
		return true
	case '[', '{':
		return false
	default:
		var err error
		n, err = strconv.ParseFloat(string(raw), 64)
		if err != nil {
			return false
		}
	}
	if c.low < 0 || n < c.min {
		c.min, c.low = n, i
	}
	if c.high < 0 || n > c.max {
		c.max, c.high = n, i
	}
	return true
}

// Accept a flat list, an envelope with a list, or a dictionary of records.
// Keep complete rows in source order and leave envelope metadata intact.
func jsonHistoryPreview(text string) string {
	var compact bytes.Buffer
	text = strings.TrimSpace(text)
	if len(text) == 0 || text[0] != '[' && text[0] != '{' {
		return ""
	}
	if json.Compact(&compact, []byte(text)) != nil || protectedJSON.Match(compact.Bytes()) {
		return ""
	}
	raw := compact.Bytes()
	list := span{data: raw}
	if raw[0] == '{' {
		fields, unique := list.object()
		if !unique {
			return ""
		}
		for _, v := range fields {
			if v.data[0] == '[' {
				if list.data[0] == '[' {
					return "" // ambiguous which list the coverage describes
				}
				list = v
			}
		}
	} else if raw[0] != '[' {
		return ""
	}
	var rows [][]byte
	columns := make(map[string]*jsonColumn)
	observe := func(key string, v span) bool {
		c := columns[key]
		if c == nil {
			if len(columns) >= 32 {
				return false
			}
			c = &jsonColumn{values: make(map[string][]int), low: -1, high: -1}
			columns[key] = c
		}
		return c.observe(len(rows), v.data)
	}
	start := list.at + 1
	valid := true
	var schema fields
	var exceptions []int
	ok := list.children(list.data[0], func(_ string, row span) {
		if !valid || len(rows) >= 4096 {
			valid = false
			return
		}
		if row.data[0] == '{' {
			fields, unique := row.object()
			if !unique || len(fields) == 0 || len(rows) > 0 && schema == nil {
				valid = false
				return
			}
			if schema == nil {
				schema = fields
			}
			different := len(fields) != len(schema)
			for key, v := range fields {
				different = different || schema[key].data == nil || scalarKind(schema[key].data) != scalarKind(v.data)
				valid = valid && observe(key, v)
			}
			if different {
				exceptions = append(exceptions, len(rows))
			}
		} else {
			valid = list.data[0] == '[' && schema == nil && observe("", row)
			if len(rows) > 0 && scalarKind(rows[0]) != scalarKind(row.data) {
				exceptions = append(exceptions, len(rows))
			}
		}
		end := row.at + len(row.data)
		rows = append(rows, raw[start:end]) // include the key for dictionaries
		start = end + 1
	})
	if !ok || !valid || len(rows) < 16 {
		return ""
	}
	keep := make([]bool, len(rows))
	for i := 0; i <= 8; i++ {
		keep[i*(len(rows)-1)/8] = true
	}
	for _, i := range exceptions {
		keep[i] = true
	}
	for _, c := range columns {
		if c.low >= 0 {
			keep[c.low], keep[c.high] = true, true
		}
		for _, indexes := range c.values {
			for _, i := range indexes {
				keep[i] = true
			}
		}
	}
	var sample strings.Builder
	sample.Write(raw[:list.at+1])
	var shown []int
	for i, selected := range keep {
		if selected {
			if len(shown) == 48 || sample.Len() > 16<<10 {
				return ""
			}
			if len(shown) > 0 {
				sample.WriteByte(',')
			}
			sample.Write(rows[i])
			shown = append(shown, i)
		}
	}
	sample.Write(raw[list.at+len(list.data)-1:])
	if len(shown) == len(rows) || sample.Len() > 16<<10 {
		return ""
	}
	return fmt.Sprintf("[Earlier JSON sample. Showing %d of %d rows, zero-based indexes %v. Retrieve for omitted rows.]\n%s", len(shown), len(rows), shown, sample.String())
}
