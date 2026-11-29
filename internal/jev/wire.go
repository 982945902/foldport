package jev

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

// Spans refer to the caller's wire bytes. Render can splice just an output
// value without re-encoding unknown fields (or even changing whitespace).
type span struct {
	data []byte
	at   int
}

type valueSize int

func (n *valueSize) UnmarshalJSON(b []byte) error { *n = valueSize(len(b)); return nil }

func (v span) children(kind byte, visit func(string, span)) bool {
	if len(v.data) == 0 || v.data[0] != kind {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(v.data))
	if _, err := d.Token(); err != nil {
		return false
	}
	var size valueSize
	for d.More() {
		var key string
		if kind == '{' {
			t, err := d.Token()
			if err != nil {
				return false
			}
			key = t.(string)
		}
		if err := d.Decode(&size); err != nil {
			return false
		}
		end := int(d.InputOffset())
		start := end - int(size)
		visit(key, span{v.data[start:end], v.at + start})
	}
	_, err := d.Token()
	return err == nil && len(bytes.TrimSpace(v.data[d.InputOffset():])) == 0
}

type fields map[string]span

func (v span) object() (fields, bool) {
	var f fields
	unique := true
	ok := v.children('{', func(k string, value span) {
		if f == nil {
			f = make(fields)
		}
		if _, ok := f[k]; ok {
			unique = false
		}
		f[k] = value
	})
	return f, ok && unique
}

func (v span) str() (string, bool) {
	var s string
	if len(v.data) == 0 || v.data[0] != '"' || json.Unmarshal(v.data, &s) != nil {
		return "", false
	}
	return s, true
}

func (f fields) text(k string) string { s, _ := f[k].str(); return s }
func (f fields) set(k string) bool {
	return f[k].data != nil && !bytes.Equal(f[k].data, []byte("null"))
}

func (f fields) complete() bool {
	return (f["status"].data == nil || f.text("status") == "completed") &&
		(f["is_error"].data == nil || bytes.Equal(f["is_error"].data, []byte("false")))
}

func (f fields) supported(extra string, call bool) bool {
	for k := range f {
		switch k {
		case "type", "id", "call_id", "status", "is_error":
		case extra:
		case "name", "namespace":
			if !call {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func retrieveAvailable(f fields, tool string) bool {
	if f.set("tool_choice") && f.text("tool_choice") != "auto" && f.text("tool_choice") != "required" {
		return false
	}
	found, valid := false, true
	ok := f["tools"].children('[', func(_ string, v span) {
		t, unique := v.object()
		if t.text("name") == tool {
			deferred := t["defer_loading"].data
			valid = valid && !found && unique && t.text("type") == "function" && (deferred == nil || bytes.Equal(deferred, []byte("false")))
			found = true
		}
	})
	return ok && found && valid
}

const compactAnchor = "You are performing a CONTEXT CHECKPOINT COMPACTION."

// Only a wholly textual latest user message is a task. The compact detector
// separately follows Codex's concatenated-text rule, including mixed arrays.
func userText(v span) (task string, compact bool) {
	if s, ok := v.str(); ok {
		return s, strings.HasPrefix(strings.TrimLeftFunc(s, unicode.IsSpace), compactAnchor)
	}
	var parts []string
	plain := true
	v.children('[', func(_ string, value span) {
		p, ok := value.object()
		s, textual := p["text"].str()
		switch p.text("type") {
		case "input_text", "text", "output_text", "":
			if textual {
				parts = append(parts, s)
			}
		default:
			textual = false
		}
		plain = plain && ok && textual && (p.text("type") == "input_text" || p.text("type") == "text") && len(p) == 2
	})
	if plain {
		task = strings.Join(parts, "\n")
	}
	return task, strings.HasPrefix(strings.TrimLeftFunc(strings.Join(parts, ""), unicode.IsSpace), compactAnchor)
}

type exchange struct {
	id, tool, args, typ    string
	call, result, output   span
	callIndex, resultIndex int
	callMeta, resultMeta   [4]string // item id, namespace, status, explicit is_error
	ambiguous              bool
	eligible               bool
}

func provenance(f fields) [4]string {
	return [4]string{f.text("id"), string(f["namespace"].data), f.text("status"), string(f["is_error"].data)}
}

type request struct {
	ready, native, continuation bool
	task                        string
	lastUser, trailing          int
	byID                        map[string]*exchange
	results                     []*exchange // first result per ID, in input order
}

func inspect(body []byte, tool string) (request, error) {
	var r request
	trim := bytes.TrimSpace(body)
	root := span{trim, bytes.Index(body, trim)}
	f, unique := root.object()
	if !unique {
		if !json.Valid(body) || len(trim) == 0 || trim[0] != '{' {
			return r, errors.New("Jev requires a valid Responses object")
		}
		return r, nil // ambiguous root, including possible continuations
	}
	r.continuation = f.set("previous_response_id") || f.set("conversation")
	if r.continuation {
		return r, nil
	}
	r.byID = make(map[string]*exchange)
	r.lastUser = -1
	full := !f.set("context_management")
	compact := false
	index := 0
	pending := 0
	providerIDs := make(map[string]bool)
	array := f["input"].children('[', func(_ string, item span) {
		i := index
		index++
		p, ok := item.object()
		full = full && ok
		typ := p.text("type")
		if typ != "function_call_output" && typ != "custom_tool_call_output" {
			r.trailing = i + 1
		}
		if _, has := p["id"]; has {
			id := p.text("id")
			full = full && id != "" && !providerIDs[id]
			providerIDs[id] = true
		}
		switch typ {
		case "", "message":
			content := p["content"]
			full = full && (typ == "message" || p["type"].data == nil) && len(content.data) > 0 && (content.data[0] == '"' || content.data[0] == '[')
			compact = false
			switch p.text("role") {
			case "user":
				r.lastUser = i
				r.task, compact = userText(content)
				if !p.complete() {
					r.task = ""
				}
			case "system", "developer":
			case "assistant":
				full = full && r.lastUser >= 0
			default:
				full = false
			}
		case "reasoning":
			full = full && r.lastUser >= 0
		case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			id := p.text("call_id")
			if strings.TrimSpace(id) == "" {
				full = false
				return
			}
			x := r.byID[id]
			if x == nil {
				x = &exchange{id: id}
				r.byID[id] = x
			}
			if !strings.HasSuffix(typ, "_output") {
				x.ambiguous = x.ambiguous || x.call.data != nil || x.result.data != nil || !ok
				full = full && x.call.data == nil && r.lastUser >= 0
				x.call, x.callIndex, x.tool, x.typ = item, i, p.text("name"), typ
				key := "arguments"
				if typ == "custom_tool_call" {
					key = "input"
				}
				x.args, ok = p[key].str()
				x.eligible = ok && x.tool != "" && p.complete() && p.supported(key, true)
				x.callMeta = provenance(p)
				pending++
				return
			}
			if x.result.data == nil {
				r.results = append(r.results, x)
			} else {
				full = false
				x.ambiguous = true
			}
			full = full && x.call.data != nil && typ == x.typ+"_output" && p["output"].data != nil
			x.result, x.output, x.resultIndex = item, p["output"], i
			x.eligible = x.eligible && ok && typ == x.typ+"_output" && p.complete() && p.supported("output", false)
			x.resultMeta = provenance(p)
			pending--
		default:
			full = false
		}
	})
	r.native = !f.set("context_management") && !compact && retrieveAvailable(f, tool)
	r.ready = array && full && r.lastUser >= 0 && pending == 0 && r.native
	return r, nil
}
