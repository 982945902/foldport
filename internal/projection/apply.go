package projection

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"

	"foldport/internal/history"
	"foldport/internal/workflow"
)

func (t *Turn) recognizeRecall(text string) bool {
	var previous []Excerpt
	if err := json.Unmarshal([]byte(strings.TrimPrefix(text, recallHeader)), &previous); err != nil || len(previous) == 0 {
		return false
	}
	for _, e := range previous {
		if e.Ref == "" || e.Text == "" {
			return false
		}
	}
	if t.recalled == nil {
		t.recalled = make(map[string][]string)
	}
	for _, e := range previous {
		t.recalled[e.Ref] = append(t.recalled[e.Ref], e.Text)
	}
	return true
}

// Apply committed projections before budgeting additional recall. Opaque input
// items travel as RawMessage throughout, including when a block is restored.
func (t *Turn) Apply(inputs workflow.Inputs, contextTokens int) ([]byte, error) {
	results := t.results(inputs)
	if len(results) == 0 {
		return t.body, nil
	}
	cuts := make(map[int]string)
	var entries, snippets []Excerpt
	for _, r := range results {
		for _, p := range r.Replacements {
			if !t.matchesTool(p) {
				continue
			}
			if old, ok := cuts[p.Index]; !ok || len(p.Text) < len(old) {
				cuts[p.Index] = p.Text
			}
		}
		entries = append(entries, r.Entries...)
		for _, h := range r.Hits {
			snippets = append(snippets, Excerpt{h.Ref, h.Kind, h.Snippet, true})
		}
	}
	items := t.items
	base := t.body
	if len(cuts) != 0 {
		items = slices.Clone(items)
		for i, text := range cuts {
			var item map[string]json.RawMessage
			if err := json.Unmarshal(items[i], &item); err != nil {
				return nil, err
			}
			item["output"], _ = json.Marshal(text)
			raw, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			items[i] = raw
		}
		var err error
		base, err = t.withItems(items)
		if err != nil {
			return nil, err
		}
	}
	items, base, err := t.applyExpansions(results, items, base, contextTokens)
	if err != nil {
		return nil, err
	}
	if (len(entries) == 0 && len(snippets) == 0) || (!t.scalar && items == nil) {
		return base, nil
	}
	remaining := MaxRecallBytes
	if contextTokens > 0 {
		remaining = min(remaining, contextTokens-tokenEstimate(base))
	}
	if remaining <= 0 {
		return base, nil
	}

	// Prefer a retrieved excerpt over a search snippet for the same ref.
	candidates := append(entries, snippets...)
	var selected []Excerpt
	seen := make(map[string]bool)
	var message json.RawMessage
	for _, candidate := range candidates {
		if seen[candidate.Ref] || candidate.Text == "" || t.alreadyPresent(candidate, cuts) {
			continue
		}
		for candidate.Text != "" {
			proposed := append(selected, candidate)
			records, err := json.Marshal(proposed)
			if err != nil {
				return nil, err
			}
			raw := userMessage(recallHeader + string(records))
			if len(raw) <= MaxRecallBytes && tokenEstimate(raw)+4 <= remaining {
				selected = proposed
				message = raw
				seen[candidate.Ref] = true
				break
			}
			candidate.Text = Prefix(candidate.Text, len(candidate.Text)/2)
			candidate.Partial = true
		}
	}
	if len(message) == 0 {
		return base, nil
	}
	if t.scalar {
		original, _ := rawString(t.object["input"])
		items = []json.RawMessage{message, userMessage(original)}
	} else {
		// Put recall before a trailing user question. Otherwise append after
		// the original sequence so call and output items stay together.
		at := len(items)
		if at > 0 {
			var last struct {
				Role string `json:"role"`
				Type string `json:"type"`
			}
			if json.Unmarshal(items[at-1], &last) == nil && last.Role == "user" && (last.Type == "" || last.Type == "message") {
				at--
			}
		}
		withRecall := make([]json.RawMessage, 0, len(items)+1)
		withRecall = append(withRecall, items[:at]...)
		withRecall = append(withRecall, message)
		items = append(withRecall, items[at:]...)
	}
	body, err := t.withItems(items)
	if err != nil {
		return nil, err
	}
	if contextTokens > 0 && tokenEstimate(body) > contextTokens {
		return base, nil
	}
	return body, nil
}

// A replacement must still identify a committed tool output at this input index.
func (t *Turn) matchesTool(p Replacement) bool {
	if t.preserveTools || p.Ref == "" {
		return false
	}
	i := sort.Search(len(t.sources), func(i int) bool { return t.sources[i].index >= p.Index })
	if i == len(t.sources) {
		return false
	}
	s := t.sources[i]
	return s.index == p.Index && s.kind == "tool" && s.ref == p.Ref
}

func userMessage(text string) json.RawMessage {
	b, _ := json.Marshal(struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{"user", text})
	return b
}

func (t *Turn) alreadyPresent(e Excerpt, cuts map[int]string) bool {
	for _, prior := range t.recalled[e.Ref] {
		if strings.Contains(prior, e.Text) {
			return true
		}
	}
	for _, s := range t.sources {
		if s.kind != e.Kind {
			continue
		}
		if newText, cut := cuts[s.index]; cut {
			if strings.Contains(newText, e.Text) {
				return true
			}
			continue
		}
		if s.ref == e.Ref || (s.ref == "" && strings.Contains(s.text, e.Text)) {
			return true
		}
	}
	return false
}

func (t *Turn) withItems(items []json.RawMessage) ([]byte, error) {
	input, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	object := maps.Clone(t.object)
	object["input"] = input
	// Encoding with HTML escaping disabled avoids growing tool-heavy
	// requests with unnecessary escapes when reserializing opaque fields.
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(object); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func (t *Turn) applyExpansions(results []*Result, items []json.RawMessage, base []byte, contextTokens int) ([]json.RawMessage, []byte, error) {
	var replacements map[int][]json.RawMessage
	var used, extraItems int
	for _, result := range results {
		x := result.Expansion
		if x == nil || len(x.Items) == 0 || x.Index < 0 || x.Index >= len(items) || replacements[x.Index] != nil || history.SummaryRef(items[x.Index]) != x.Ref {
			continue
		}
		if replacements == nil {
			replacements = make(map[int][]json.RawMessage)
			used = tokenEstimate(base)
		}
		originalTokens := 0
		for _, item := range x.Items {
			originalTokens += tokenEstimate(item) + 1
		}
		growth := originalTokens - tokenEstimate(items[x.Index])
		if contextTokens > 0 && growth > contextTokens-used {
			continue
		}
		used += growth
		replacements[x.Index] = x.Items
		extraItems += len(x.Items) - 1
	}
	if len(replacements) == 0 {
		return items, base, nil
	}
	out := make([]json.RawMessage, 0, len(items)+extraItems)
	for i, item := range items {
		if originals := replacements[i]; originals != nil {
			out = append(out, originals...)
		} else {
			out = append(out, item)
		}
	}
	b, err := t.withItems(out)
	if err != nil {
		return nil, nil, err
	}
	if contextTokens > 0 && tokenEstimate(b) > contextTokens {
		return items, base, nil
	}
	return out, b, nil
}
