package projection

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"

	"foldport/internal/archive"
	"foldport/internal/workflow"
)

// Only exact results issued by this turn can change its request. In particular,
// external DAG operations can return arbitrary JSON, including lookalike envelopes.
type Result struct {
	Operation    string        `json:"operation"`
	Replacements []Replacement `json:"replacements,omitempty"`
	Hits         []archive.Hit `json:"hits,omitempty"`
	Entries      []Excerpt     `json:"entries,omitempty"`
	Expansion    *Expansion    `json:"expansion,omitempty"`
}

type Replacement struct {
	Index int    `json:"index"`
	Ref   string `json:"ref"`
	Text  string `json:"text"`
}
type Excerpt struct {
	Ref     string `json:"ref"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Partial bool   `json:"partial,omitempty"`
}

func (t *Turn) Issue(r *Result) (json.RawMessage, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.issued == nil {
		t.issued = make(map[[sha256.Size]byte]*Result)
	}
	t.issued[sha256.Sum256(b)] = r
	t.mu.Unlock()
	return b, nil
}

type Expansion struct {
	Index   int    `json:"index"`
	Ref     string `json:"ref"`
	Bytes   int    `json:"original_bytes"`
	Skipped string `json:"skipped,omitempty"`
	// The planner sees the reference and size, never a second copy of the block.
	Items []json.RawMessage `json:"-"`
}

// Issued recognizes an exact dependency produced by this immutable projection.
func (t *Turn) Issued(raw json.RawMessage) *Result {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.issued[sha256.Sum256(raw)]
}

func (t *Turn) results(inputs workflow.Inputs) []*Result {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.issued) == 0 {
		return nil
	}
	var out []*Result
	for _, id := range slices.Sorted(maps.Keys(inputs)) {
		raw := inputs[id]
		if r := t.issued[sha256.Sum256(raw)]; r != nil {
			out = append(out, r)
			continue
		}
		var batch workflow.Inputs
		if json.Unmarshal(raw, &batch) != nil {
			continue
		}
		for _, node := range slices.Sorted(maps.Keys(batch)) {
			if r := t.issued[sha256.Sum256(batch[node])]; r != nil {
				out = append(out, r)
			}
		}
	}
	return out
}
