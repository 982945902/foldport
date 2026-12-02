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
	history  map[[sha256.Size]byte][]int
	pointers map[string]pointer
}

type pointer struct {
	digest [sha256.Size]byte
	delta  int
}

func WithTrace(ctx context.Context) (context.Context, *Trace) {
	t := &Trace{}
	return context.WithValue(ctx, traceKey{}, t), t
}

func From(ctx context.Context) *Trace {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	return t
}

func (t *Trace) RecordHistory(before int, replacement []byte) {
	if t.history == nil {
		t.history = make(map[[sha256.Size]byte][]int)
	}
	key := sha256.Sum256(replacement)
	t.history[key] = append(t.history[key], before-Weight(replacement))
}

func (t *Trace) RecordPointer(callID string, before, replacement []byte) {
	if t.pointers == nil {
		t.pointers = make(map[string]pointer)
	}
	t.pointers[callID] = pointer{sha256.Sum256(replacement), Weight(before) - Weight(replacement)}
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
	return matches[0], true
}

func (t *Trace) MatchPointer(callID string, raw []byte) int {
	if t == nil {
		return 0
	}
	if p, ok := t.pointers[callID]; ok && p.digest == sha256.Sum256(raw) {
		delete(t.pointers, callID)
		return p.delta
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
