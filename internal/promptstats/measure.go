package promptstats

import (
	"bytes"
	"context"
	"crypto/sha256"
	"unicode/utf8"

	"foldport/internal/ompwire"
)

type traceKey struct{}

// Trace keeps only weights and fingerprints. Matching the final payload avoids
// counting a replacement discarded by a later projection or fallback.
type Trace struct {
	lineage  string
	history  map[[sha256.Size]byte][]replacementWeight
	pointers map[pointerKey]pointer
	emitted  []replacement
}

type pointerKey struct{ callID, field string }

type pointer struct {
	digest [sha256.Size]byte
	proof  string
	weight replacementWeight
}

type replacementWeight struct{ original, replacement int }

func (w replacementWeight) delta() int { return w.original - w.replacement }

type replacementKind uint8

const (
	historyReplacement replacementKind = iota
	pointerReplacement
)

type replacement struct {
	kind   replacementKind
	digest [sha256.Size]byte
	weight replacementWeight
}

func WithTrace(ctx context.Context, lineage string) (context.Context, *Trace) {
	t := &Trace{lineage: lineage}
	return context.WithValue(ctx, traceKey{}, t), t
}

func From(ctx context.Context) *Trace {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	return t
}

func (t *Trace) Reset() { *t = Trace{lineage: t.lineage} }

// Finish releases projection candidates once the final input has been measured.
func (t *Trace) Finish() { t.history, t.pointers = nil, nil }

func (t *Trace) RecordHistory(before int, replacement []byte) {
	if t.history == nil {
		t.history = make(map[[sha256.Size]byte][]replacementWeight)
	}
	key := sha256.Sum256(replacement)
	t.history[key] = append(t.history[key], replacementWeight{before, Weight(replacement)})
}

func (t *Trace) RecordPointer(callID, field, proof string, before, replacement []byte) {
	if t.pointers == nil {
		t.pointers = make(map[pointerKey]pointer)
	}
	p := pointer{digest: sha256.Sum256(replacement), weight: replacementWeight{Weight(before), Weight(replacement)}}
	if t.lineage != "" {
		p.proof = proof
	}
	t.pointers[pointerKey{callID, field}] = p
}

func (t *Trace) MatchHistory(raw []byte) (delta int, matched bool) {
	if t == nil || len(t.history) == 0 {
		return 0, false
	}
	key := sha256.Sum256(raw)
	matches := t.history[key]
	if len(matches) == 0 {
		return 0, false
	}
	t.history[key] = matches[1:]
	if t.lineage != "" {
		// The actual emitted summary includes its archive fold reference.
		t.emitted = append(t.emitted, replacement{historyReplacement, key, matches[0]})
	}
	return matches[0].delta(), true
}

func (t *Trace) MatchPointer(callID, field string, raw []byte) int {
	if t == nil {
		return 0
	}
	key := pointerKey{callID, field}
	if p, ok := t.pointers[key]; ok && p.digest == sha256.Sum256(raw) {
		delete(t.pointers, key)
		if t.lineage != "" {
			// The Jev view proof already binds the tool, call and original result.
			var evidence [2 * sha256.Size]byte
			proof := sha256.Sum256([]byte(p.proof))
			copy(evidence[:sha256.Size], proof[:])
			copy(evidence[sha256.Size:], p.digest[:])
			t.emitted = append(t.emitted, replacement{pointerReplacement, sha256.Sum256(evidence[:]), p.weight})
		}
		return p.weight.delta()
	}
	return 0
}

// Weight is a text estimate in quarter-token units. Keep transport-only media
// and opaque reasoning payloads out of the estimate rather than pricing their
// base64 or URL strings as if they were text shown to a model.
func Weight(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	if !bytes.Contains(raw, []byte(`"image_url"`)) && !bytes.Contains(raw, []byte(`"file_data"`)) && !bytes.Contains(raw, []byte(`"encrypted_content"`)) {
		return wireWeight(raw)
	}
	return visibleWeight(raw, 8)
}

func wireWeight(raw []byte) int {
	weight := len(raw)
	for _, c := range raw {
		if c >= utf8.RuneSelf {
			weight++
		}
	}
	return weight
}

func visibleWeight(raw []byte, depth int) int {
	if depth == 0 || raw[0] != '[' && raw[0] != '{' {
		return wireWeight(raw)
	}
	weight, last := 0, 0
	ompwire.Children(raw, raw[0], func(key string, at int, value []byte) {
		weight += wireWeight(raw[last:at])
		switch key {
		case "image_url", "file_data", "encrypted_content":
		default:
			weight += visibleWeight(value, depth-1)
		}
		last = at + len(value)
	})
	return weight + wireWeight(raw[last:])
}

func Tokens(weight int) int {
	if weight < 0 {
		return -Tokens(-weight)
	}
	return (weight + 3) / 4
}
