package projection

import (
	"encoding/json"

	"foldport/internal/toolresult"
)

// inputBytes refers to the immutable Responses item. Decode shell arguments only
// after the tool name is known, so a large write payload need not be copied here.
type inputBytes []byte

func (v *inputBytes) UnmarshalJSON(data []byte) error { *v = data; return nil }

type invocation struct{ name, arguments string }

func (t *Turn) indexCalls() {
	type pair struct {
		invocation
		called  bool
		output  int // 1-based result position; zero until a matching call returns
		invalid bool
	}
	calls := make(map[string]pair)
	for i, item := range t.items {
		var m struct {
			Type, Name, Namespace, Status string
			ID                            string `json:"call_id"`
			Error                         bool   `json:"is_error"`
			Arguments                     inputBytes
		}
		if json.Unmarshal(item, &m) != nil || m.ID == "" {
			continue
		}
		p := calls[m.ID]
		switch m.Type {
		case "function_call":
			p.invalid = p.invalid || p.called || p.output != 0 || m.Name == ""
			p.called = true
			p.name = toolresult.QualifiedName(m.Namespace, m.Name)
			if toolresult.IsShell(p.name) {
				if json.Unmarshal(m.Arguments, &p.arguments) != nil {
					p.invalid = true
				}
			}
		case "function_call_output":
			p.invalid = p.invalid || !p.called || p.output != 0
			p.output = i + 1
		default:
			p.invalid = true
		}
		p.invalid = p.invalid || m.Error || (m.Status != "" && m.Status != "completed")
		calls[m.ID] = p
	}
	t.callByItem = make(map[int]invocation, len(calls))
	for _, p := range calls {
		if !p.invalid && p.called && p.output != 0 {
			t.callByItem[p.output-1] = p.invocation
		}
	}
}

// NamedTools only yields complete, unambiguous, previously archived results.
// Native first-view ownership takes precedence, including an existing FULL decision.
func (t *Turn) NamedTools(yield func(ToolOutput) bool) {
	if t.preserveTools {
		return
	}
	t.callIndex.Do(t.indexCalls)
	t.Tools(func(s ToolOutput) bool {
		call, ok := t.callByItem[s.Index]
		if !ok {
			return true
		}
		s.Name, s.Arguments = call.name, call.arguments
		return yield(s)
	})
}
