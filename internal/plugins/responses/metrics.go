package responses

import (
	"bytes"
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

func snapshotPrompt(before, sent []byte, window int, trace *promptstats.Trace, captureFolds bool) (promptstats.Snapshot, []promptstats.HandoffFold) {
	final := measurePrompt(sent, trace, true, captureFolds)
	original := final.totalWeight()
	if len(before) != len(sent) || len(before) != 0 && &before[0] != &sent[0] {
		original = measurePrompt(before, nil, false, false).totalWeight()
	}
	s := promptstats.Snapshot{
		At: time.Now().UTC(), Model: final.model, Window: window,
		InputTokens: promptstats.Tokens(original), SentTokens: promptstats.Tokens(final.totalWeight()),
		FoldTokens: promptstats.Tokens(final.fold), PointerTokens: promptstats.Tokens(final.pointer),
		Parts: make(map[string]int, len(partNames)),
	}
	s.SavedTokens = s.FoldTokens + s.PointerTokens
	weight := 0
	for i, part := range partNames {
		// Round across buckets so their sum always equals the displayed total.
		next := weight + final.weights[i]
		s.Parts[part] = promptstats.Tokens(next) - promptstats.Tokens(weight)
		weight = next
	}
	return s, final.folds
}

func measurePrompt(body []byte, trace *promptstats.Trace, classify, captureFolds bool) (m promptMeasure) {
	wireValue{raw: body}.children('{', func(key string, field wireValue) {
		switch key {
		case "model":
			if classify {
				m.model = field.text()
			}
		case "instructions":
			m.weights[instructions] += promptstats.Weight(field.raw)
		case "tools":
			m.weights[tools] += promptstats.Weight(field.raw)
		case "input":
			if len(field.raw) != 0 && field.raw[0] == '"' {
				m.weights[dialogue] += promptstats.Weight(field.raw)
				return
			}
			field.children('[', func(_ string, item wireValue) {
				category := other
				if classify {
					category = m.classify(item, trace, captureFolds)
				}
				m.weights[category] += promptstats.Weight(item.raw)
			})
		}
	})
	return m
}

func (m *promptMeasure) classify(item wireValue, trace *promptstats.Trace, captureFolds bool) int {
	var role, kind string
	var output, arguments, callID wireValue
	item.children('{', func(key string, field wireValue) {
		switch key {
		case "type":
			kind = field.text()
		case "role":
			role = field.text()
		case "output":
			output = field
		case "arguments":
			arguments = field
		case "call_id":
			callID = field
		}
	})
	switch kind {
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
		if history.IsCompactHandoff(item.raw) {
			return summaries
		}
		return dialogue
	default:
		return other
	}
}

// Keep a small, chronological suffix and only one excerpt per archive ref.
func (m *promptMeasure) keepFold(ref, text string) {
	const maxFolds, maxExcerptBytes = 4, 384
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	for i, fold := range m.folds {
		if fold.Ref == ref {
			copy(m.folds[i:], m.folds[i+1:])
			m.folds = m.folds[:len(m.folds)-1]
			break
		}
	}
	if len(text) > maxExcerptBytes {
		end := maxExcerptBytes - len("…")
		for !utf8.RuneStart(text[end]) {
			end--
		}
		ref, text = strings.Clone(ref), text[:end]+"…"
	}
	if m.folds == nil {
		m.folds = make([]promptstats.HandoffFold, 0, maxFolds)
	}
	if len(m.folds) == maxFolds {
		copy(m.folds, m.folds[1:])
		m.folds = m.folds[:maxFolds-1]
	}
	m.folds = append(m.folds, promptstats.HandoffFold{Ref: ref, Text: text})
}
