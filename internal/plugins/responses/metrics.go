package responses

import (
	"bytes"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/history"
	"foldport/internal/promptstats"
)

var partNames = [...]string{"instructions", "tools", "dialogue", "toolResults", "summaries", "pointers", "other"}

const (
	instructions = iota
	tools
	dialogue
	toolResults
	summaries
	pointers
	other
)

type promptMeasure struct {
	reasoning     promptstats.ReasoningStats
	weights       [len(partNames)]int
	fold, pointer int
	model         string
	folds         []promptstats.HandoffFold
}

func (m promptMeasure) totalWeight() int {
	var total int
	for _, weight := range m.weights {
		total += weight
	}
	return total
}

func snapshotPrompt(before, sent []byte, window int, trace *promptstats.Trace, captureFolds bool, inspector *promptInspector) (promptstats.Snapshot, []promptstats.HandoffFold) {
	final := measurePrompt(sent, trace, true, captureFolds, inspector)
	original := final.totalWeight()
	if len(before) != len(sent) || len(before) != 0 && &before[0] != &sent[0] {
		original = measurePrompt(before, nil, false, false, nil).totalWeight()
	}
	s := promptstats.Snapshot{
		At: time.Now().UTC(), Model: final.model, Window: window,
		InputTokens: promptstats.Tokens(original), SentTokens: promptstats.Tokens(final.totalWeight()),
		FoldTokens: promptstats.Tokens(final.fold), PointerTokens: promptstats.Tokens(final.pointer),
		Parts: make(map[string]int, len(partNames)),
		Reasoning: &final.reasoning,
	}
	s.SavedTokens = s.FoldTokens + s.PointerTokens
	if inspector != nil {
		s.Capture = &inspector.capture
	}
	weight := 0
	for i, part := range partNames {
		// Round across buckets so their sum always equals the displayed total.
		next := weight + final.weights[i]
		s.Parts[part] = promptstats.Tokens(next) - promptstats.Tokens(weight)
		weight = next
	}
	return s, final.folds
}

func measurePrompt(body []byte, trace *promptstats.Trace, classify, captureFolds bool, inspector *promptInspector) (m promptMeasure) {
	wireValue{raw: body}.children('{', func(key string, field wireValue) {
		switch key {
		case "model":
			if classify {
				m.model = field.text()
			}
		case "instructions":
			weight := promptstats.Weight(field.raw)
			m.weights[instructions] += weight
			if inspector != nil {
				inspector.instructions(field, weight)
			}
		case "tools":
			m.weights[tools] += promptstats.Weight(field.raw)
			if inspector != nil {
				inspector.schemas(field, "", 0)
			}
		case "input":
			if len(field.raw) != 0 && field.raw[0] == '"' {
				weight := promptstats.Weight(field.raw)
				m.weights[dialogue] += weight
				if inspector != nil {
					inspector.message(field, dialogue, weight, "user")
				}
				return
			}
			field.children('[', func(_ string, item wireValue) {
				category := other
				if classify {
					category = m.classify(item, trace, captureFolds, inspector)
				}
				weight := promptstats.Weight(item.raw)
				m.weights[category] += weight
				if inspector != nil {
					inspector.input(item, category, weight)
				}
			})
		}
	})
	return m
}

func (m *promptMeasure) classify(item wireValue, trace *promptstats.Trace, captureFolds bool, inspector *promptInspector) int {
	var role, kind string
	var output, arguments, callID, encrypted wireValue
	item.children('{', func(key string, field wireValue) {
		switch key {
		case "type":
			kind = field.text()
		case "role":
			role = field.text()
		case "output":
			output = field
		case "encrypted_content":
			encrypted = field
		case "arguments":
			arguments = field
		case "call_id":
			callID = field
		case "name", "content", "tools":
			if inspector != nil {
				inspector.field(key, field)
			}
		}
	})
	if inspector != nil {
		inspector.role, inspector.kind, inspector.output, inspector.arguments, inspector.callID = role, kind, output, arguments, callID
	}
	switch kind {
	case "reasoning":
		m.reasoning.AddItem(item.raw, encrypted.raw)
	case "function_call":
		if saved := trace.MatchPointer(callID.text(), "arguments", arguments.raw); saved > 0 {
			m.pointer += saved
			return pointers
		}
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "shell_call_output", "apply_patch_call_output", "mcp_call":
		if bytes.Contains(output.raw, []byte(archive.ToolHeader)) && archive.IsToolPointer(output.text()) {
			m.pointer += trace.MatchPointer(callID.text(), "output", output.raw)
			return pointers
		}
		return toolResults
	case "tool_search_output", "mcp_list_tools", "additional_tools":
		return tools
	}
	switch role {
	case "developer", "system":
		return instructions
	case "assistant":
		if bytes.Contains(item.raw, []byte("[Foldport history fold: ")) {
			if ref, text := history.SummaryContent(item.raw); ref != "" {
				delta, matched := trace.MatchHistory(item.raw)
				m.fold += delta
				if captureFolds && matched {
					m.keepFold(ref, text)
				}
				return summaries
			}
		}
		return dialogue
	case "user":
		if history.IsHandoff(item.raw) {
			return summaries
		}
		return dialogue
	default:
		return other
	}
}

// Keep the latest occurrence of each ref and each visible excerpt. Selection
// only affects the handoff, after the complete fold has been measured.
func (m *promptMeasure) keepFold(ref, text string) {
	const maxFolds, maxExcerptBytes = 4, 384
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if len(text) > maxExcerptBytes {
		// Give both the opening request and closing outcome space.
		const budget = maxExcerptBytes - len("…")
		end := budget / 2
		for !utf8.RuneStart(text[end]) {
			end--
		}
		start := len(text) - (budget - end)
		for !utf8.RuneStart(text[start]) {
			start++
		}
		ref, text = strings.Clone(ref), text[:end]+"…"+text[start:]
	}
	if m.folds == nil {
		m.folds = make([]promptstats.HandoffFold, 0, maxFolds+1)
	}
	m.folds = slices.DeleteFunc(m.folds, func(fold promptstats.HandoffFold) bool {
		return fold.Ref == ref || fold.Text == text
	})
	m.folds = append(m.folds, promptstats.HandoffFold{Ref: ref, Text: text})
	if len(m.folds) > maxFolds {
		i := redundantFold(m.folds)
		m.folds = slices.Delete(m.folds, i, i+1)
	}
}

// On overflow, prefer dropping the older of two updates that repeat most of
// their text around a changed span. Otherwise evict the oldest as usual.
func redundantFold(folds []promptstats.HandoffFold) int {
	drop, best := 0, 0.5
	for i, earlier := range folds {
		for _, later := range folds[i+1:] {
			a, b := earlier.Text, later.Text
			size := max(len(a), len(b))
			for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
				_, n := utf8.DecodeRuneInString(a)
				if !strings.HasPrefix(b, a[:n]) {
					break
				}
				a, b = a[n:], b[n:]
			}
			for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
				_, n := utf8.DecodeLastRuneInString(a)
				if !strings.HasSuffix(b, a[len(a)-n:]) {
					break
				}
				a, b = a[:len(a)-n], b[:len(b)-n]
			}
			shared := float64(size-max(len(a), len(b))) / float64(size)
			if shared > best {
				drop, best = i, shared
			}
		}
	}
	return drop
}
