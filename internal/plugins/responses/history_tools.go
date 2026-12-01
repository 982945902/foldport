package responses

import (
	"bytes"
	"encoding/json"
	"strings"

	"foldport/internal/ompwire"
	"foldport/internal/toolresult"
)

// filterHistoryTools is gated by a native structured declaration. A request
// that only advertises legacy compress keeps its legacy behavior.
func filterHistoryTools(body []byte, offers bool) []byte {
	if !bytes.Contains(body, []byte(toolresult.SummaryTool)) && !bytes.Contains(body, []byte(`\u`)) {
		return body
	}
	input := bytes.TrimLeft(body, " \t\r\n")
	root := wireValue{input, len(body) - len(input)}
	var tools, choice wireValue
	unique := true
	if !root.children('{', func(key string, value wireValue) {
		switch key {
		case "tools":
			unique = unique && tools.raw == nil
			tools = value
		case "tool_choice":
			unique = unique && choice.raw == nil
			choice = value
		}
	}) || !unique {
		return body
	}

	selection := readTool(choice)
	filter := historyToolFilter{offers: offers}
	switch selection.kind.text() {
	case "function":
		filter.forced = selection.functionName()
	case "allowed_tools":
		filter.allowed = true
	}
	kept := filter.edits.pruneArray(tools, func(value wireValue) bool {
		return filter.keep(value, "")
	})
	if !filter.structured || len(filter.edits) == 0 {
		return body
	}

	var choiceEdits wireEdits
	switch {
	case filter.forcedRemoved || (!kept && choice.text() == "required"):
		choiceEdits = append(choiceEdits, wireEdit{choice.at, choice.end(), `"auto"`})
	case len(filter.removed) != 0:
		kept := choiceEdits.pruneArray(selection.tools, func(value wireValue) bool {
			entry := readTool(value)
			if entry.kind.text() != "function" {
				return true
			}
			_, removed := filter.removed[entry.functionName()]
			return !removed
		})
		if !kept && len(choiceEdits) != 0 {
			choiceEdits = append(choiceEdits[:0], wireEdit{choice.at, choice.end(), `"none"`})
		}
	}
	if choice.at < tools.at {
		return applyWireEdits(body, choiceEdits, filter.edits)
	}
	return applyWireEdits(body, filter.edits, choiceEdits)
}

type historyToolFilter struct {
	edits         wireEdits
	offers        bool
	structured    bool
	forced        string
	forcedRemoved bool
	allowed       bool
	removed       map[string]struct{}
}

func (f *historyToolFilter) keep(value wireValue, namespace string) bool {
	tool := readTool(value)
	name := tool.name.text()
	switch tool.kind.text() {
	case "namespace":
		if name == "" {
			return true
		}
		namespace := toolresult.QualifiedName(namespace, name)
		before := len(f.edits)
		kept := f.edits.pruneArray(tool.tools, func(child wireValue) bool { return f.keep(child, namespace) })
		return kept || len(f.edits) == before
	case "function":
		structured := toolresult.IsSummarySubmission(name)
		if (!structured && !toolresult.IsCompression(name)) || !strings.Contains(strings.ToLower(tool.description.text()), "foldport") {
			return true
		}
		f.structured = f.structured || structured
		if structured && f.offers {
			return true
		}
		if f.forced != "" && f.forced == toolresult.QualifiedName(namespace, name) {
			if !structured {
				return true
			}
			f.forcedRemoved = true
		}
		if f.allowed {
			if f.removed == nil {
				f.removed = make(map[string]struct{})
			}
			f.removed[toolresult.QualifiedName(namespace, name)] = struct{}{}
		}
		return false
	default:
		return true
	}
}

type wireTool struct {
	kind, name, namespace, description, tools wireValue
}

func readTool(value wireValue) (tool wireTool) {
	value.children('{', func(key string, child wireValue) {
		switch key {
		case "type":
			tool.kind = child
		case "name":
			tool.name = child
		case "namespace":
			tool.namespace = child
		case "description":
			tool.description = child
		case "tools":
			tool.tools = child
		}
	})
	return tool
}

func (t wireTool) functionName() string {
	return toolresult.QualifiedName(t.namespace.text(), t.name.text())
}

type wireValue struct {
	raw []byte
	at  int
}

func (v wireValue) end() int { return v.at + len(v.raw) }

func (v wireValue) children(kind byte, visit func(string, wireValue)) bool {
	return ompwire.Children(v.raw, kind, func(key string, at int, raw []byte) {
		visit(key, wireValue{raw, v.at + at})
	})
}

func (v wireValue) text() string {
	if len(v.raw) < 2 || v.raw[0] != '"' {
		return ""
	}
	raw := v.raw[1 : len(v.raw)-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw)
	}
	var text string
	_ = json.Unmarshal(v.raw, &text)
	return text
}

type wireEdit struct {
	start, end int
	text       string
}

type wireEdits []wireEdit

// A removed leading run consumes the delimiter before the first retained
// value. Later removals consume their preceding delimiter. Nested edits are
// discarded when their entire containing declaration is removed.
func (e *wireEdits) pruneArray(array wireValue, keep func(wireValue) bool) bool {
	initial, previousEnd := len(*e), array.at+1
	leading := -1
	kept := false
	if !array.children('[', func(_ string, value wireValue) {
		before := len(*e)
		if keep(value) {
			if leading >= 0 {
				(*e)[leading].end = value.at
				leading = -1
			}
			kept = true
		} else {
			*e = (*e)[:before]
			switch {
			case kept:
				*e = append(*e, wireEdit{start: previousEnd, end: value.end()})
			case leading >= 0:
				(*e)[leading].end = value.end()
			default:
				leading = before
				*e = append(*e, wireEdit{start: value.at, end: value.end()})
			}
		}
		previousEnd = value.end()
	}) {
		*e = (*e)[:initial]
		return true
	}
	return kept
}

func applyWireEdits(body []byte, first, second wireEdits) []byte {
	groups := [2]wireEdits{first, second}
	size := len(body)
	for _, group := range groups {
		for _, edit := range group {
			size += len(edit.text) - (edit.end - edit.start)
		}
	}
	out := make([]byte, 0, size)
	previousEnd := 0
	for _, group := range groups {
		for _, edit := range group {
			out = append(out, body[previousEnd:edit.start]...)
			out = append(out, edit.text...)
			previousEnd = edit.end
		}
	}
	return append(out, body[previousEnd:]...)
}
