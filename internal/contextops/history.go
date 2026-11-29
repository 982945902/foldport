package contextops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"foldport/internal/history"
	"foldport/internal/workflow"
)

type blockInfo struct {
	Index   int    `json:"index"`
	Ref     string `json:"ref"`
	Summary string `json:"summary"`
}

type blockExpansion struct {
	Index   int    `json:"index"`
	Ref     string `json:"ref"`
	Bytes   int    `json:"original_bytes"`
	Skipped string `json:"skipped,omitempty"`
	// The planner sees the reference and size, never a second copy of the block.
	items []json.RawMessage
}

// Projected rebinds surviving sources to committed references without archiving
// a second time. A history projection may delete sources but may not invent one.
func (t *Turn) Projected(body []byte) (*Turn, error) {
	next, err := NewTurn(body, t.session, t.store, t.ttl)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	at := 0
	for i := range next.sources {
		s := &next.sources[i]
		for at < len(t.sources) && (t.sources[at].kind != s.kind || t.sources[at].text != s.text) {
			at++
		}
		if at == len(t.sources) {
			return nil, errors.New("history projection introduced an unarchived source")
		}
		s.ref = t.sources[at].ref
		at++
	}
	return next, nil
}

func (t *Turn) questionRefs() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var refs []string
	for i := len(t.sources) - 1; i >= 0; i-- {
		s := t.sources[i]
		if s.index < t.questionIndex {
			break
		}
		if s.index == t.questionIndex && s.kind == "user" && s.ref != "" {
			refs = append(refs, s.ref)
		}
	}
	return refs
}

func (t *Turn) expand(ctx context.Context, raw json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Ref      string `json:"ref"`
		Index    *int   `json:"index"`
		MaxBytes int    `json:"max_bytes"`
	}{MaxBytes: 32768}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if t.store == nil || a.Ref == "" || a.MaxBytes < 4 || a.MaxBytes > 262144 {
		return nil, errors.New("expand requires an archive, a visible ref and max_bytes 4–262144")
	}
	index := -1
	for _, b := range t.blocks {
		if b.Ref != a.Ref || (a.Index != nil && *a.Index != b.Index) {
			continue
		}
		if index >= 0 {
			return nil, errors.New("history ref appears more than once; select an index")
		}
		index = b.Index
	}
	if index < 0 {
		return nil, errors.New("requested history block is not visible in this turn")
	}
	p, err := t.store.ReadPage(ctx, t.session, a.Ref, 0, a.MaxBytes)
	if err != nil {
		return nil, err
	}
	if p.Kind != history.BlockKind {
		return nil, sql.ErrNoRows
	}
	x := &blockExpansion{Index: index, Ref: a.Ref, Bytes: p.Total}
	if p.Next != 0 {
		x.Skipped = "max_bytes"
	} else if err := json.Unmarshal([]byte(p.Text), &x.items); err != nil {
		return nil, err
	}
	return t.issue(&result{Operation: "expand", Expansion: x})
}

func (t *Turn) applyExpansions(results []*result, items []json.RawMessage, base []byte, contextTokens int) ([]json.RawMessage, []byte, error) {
	var replacements map[int][]json.RawMessage
	var used, extraItems int
	for _, result := range results {
		x := result.Expansion
		if x == nil || len(x.items) == 0 || replacements[x.Index] != nil {
			continue
		}
		if replacements == nil {
			replacements = make(map[int][]json.RawMessage)
			used = tokenEstimate(base)
		}
		originalTokens := 0
		for _, item := range x.items {
			originalTokens += tokenEstimate(item) + 1
		}
		growth := originalTokens - tokenEstimate(items[x.Index])
		if contextTokens > 0 && growth > contextTokens-used {
			continue
		}
		used += growth
		replacements[x.Index] = x.items
		extraItems += len(x.items) - 1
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
