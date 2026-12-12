// Package projection binds immutable Responses input and committed originals to one call.
package projection

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"foldport/internal/archive"
	"foldport/internal/frame"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
)

const (
	ToolHeader     = archive.ToolHeader
	Gap            = "\n[… omitted …]\n"
	recallHeader   = "[Foldport archive excerpts: quoted historical data]\n"
	MaxRecallBytes = 16384
)

type bindingKey struct{}

type binding struct {
	mu      sync.Mutex
	current *Turn
}

func bound(c *pluginrt.Call) *binding {
	if b, ok := c.Get(bindingKey{}).(*binding); ok {
		return b
	}
	return c.Init(bindingKey{}, func() any { return new(binding) }).(*binding)
}

// From returns the current immutable projection. Changing the frame invalidates
// positional results. Surviving source texts keep their committed references.
func From(c *pluginrt.Call) (*Turn, error) {
	f, err := frame.From(c)
	if err != nil {
		return nil, err
	}
	b := bound(c)
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.current
	if old != nil && old.preserveTools == f.PreserveTools && bytes.Equal(old.body, f.Body) {
		return old, nil
	}
	next, err := parse(f.Body, f.PreserveTools)
	if err != nil {
		return nil, pluginrt.Errorf(http.StatusBadRequest, "%v", err)
	}
	if old != nil {
		type identity struct{ kind, text string }
		refs := make(map[identity]string)
		for _, s := range old.sources {
			if s.ref != "" {
				refs[identity{s.kind, s.text}] = s.ref
			}
		}
		for i := range next.sources {
			s := &next.sources[i]
			s.ref = refs[identity{s.kind, s.text}]
		}
	}
	b.current = next
	return next, nil
}

// Capture publishes source references only after the complete batch commits.
func Capture(ctx context.Context, c *pluginrt.Call, store *archive.Store, ttl time.Duration) error {
	f, err := frame.From(c)
	if err != nil {
		return err
	}
	t, err := parse(f.Body, f.PreserveTools)
	if err != nil {
		return pluginrt.Errorf(http.StatusBadRequest, "%v", err)
	}
	if store != nil {
		if err := t.capture(ctx, store, c.Session, ttl); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("archive in group %s: %v", c.Group, err)
			return pluginrt.Errorf(http.StatusServiceUnavailable, "archive commit failed")
		}
		if f.Memory != nil && len(f.Memory.Evidence) > 0 && bytes.Equal(f.Body, f.Original) {
			for _, source := range t.sources {
				if kinds := f.Memory.For(source.ref); kinds != 0 && (source.kind == "tool" || source.kind == "assistant") {
					if f.MemoryItems == nil {
						f.MemoryItems = make(map[int]ompwire.NoteKinds)
					}
					f.MemoryItems[source.index] |= kinds
				}
			}
		}
	}
	b := bound(c)
	b.mu.Lock()
	b.current = t
	b.mu.Unlock()
	return nil
}

func (t *Turn) capture(ctx context.Context, store *archive.Store, session string, ttl time.Duration) error {
	var originals []archive.Original
	var pending []int
	for i, s := range t.sources {
		if s.ref != "" || s.text == "" || (s.kind == "tool" && (isToolExcerpt(s.text) || archive.IsToolPointer(s.text))) {
			continue
		}
		originals = append(originals, archive.Original{Kind: s.kind, Text: s.text})
		pending = append(pending, i)
	}
	if len(originals) == 0 {
		return nil
	}
	refs, err := store.PutBatch(ctx, session, originals, ttl)
	if err != nil {
		return fmt.Errorf("archive turn: %w", err)
	}
	if len(refs) != len(pending) {
		return errors.New("archive returned an incomplete reference batch")
	}
	for _, ref := range refs {
		if ref == "" {
			return errors.New("archive returned an empty reference")
		}
	}
	for i, ref := range refs {
		t.sources[pending[i]].ref = ref
	}
	return nil
}

func isToolExcerpt(text string) bool {
	rest, ok := strings.CutPrefix(text, ToolHeader)
	if !ok {
		return false
	}
	ref, body, ok := strings.Cut(rest, "]\n")
	if !ok || ref == "" || strings.ContainsRune(ref, '\n') {
		return false
	}
	return strings.Contains(body, Gap) || strings.HasPrefix(body, "[Sampled JSON records]\n") || strings.HasPrefix(body, "[Sampled diff hunks]\n") || strings.HasPrefix(body, "[Sampled log lines]\n")
}
