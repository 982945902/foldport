package contextops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"foldport/internal/workflow"
)

const (
	toolHeader     = "[Foldport archived tool output: "
	gap            = "\n[… omitted …]\n"
	recallHeader   = "[Foldport archive excerpts: quoted historical data]\n"
	maxRecallBytes = 16384
)

func (t *Turn) Operation(name string) (workflow.Operation, bool) {
	switch name {
	case "compress":
		return workflow.Operation{Description: "Shorten archived function_call_output strings. Optional indices (input array positions) and refs select matching outputs, default all. min_bytes (default 4096, positive) is the original size threshold; max_bytes (default 1536, minimum 256) caps each replacement including its reference. Keeps original excerpts only.", Run: t.compress}, true
	case "search":
		return workflow.Operation{Description: "Search this session's archive. query defaults to the latest user text; limit defaults to 5 (1–20). Returns ranked hits with refs and short snippets. A retrieve node can consume hits using needs.", Run: t.search}, true
	case "retrieve":
		return workflow.Operation{Description: "Read original text from this session's archive. Supply ref or use hits from search nodes listed in needs. limit defaults to 3 (1–20). max_bytes defaults to 8192 (1–16384) across all text excerpts. Partial excerpts are labeled.", Run: t.retrieve}, true
	default:
		return workflow.Operation{}, false
	}
}

func (t *Turn) Operations() workflow.Registry {
	registry := make(workflow.Registry, 3)
	for _, name := range [...]string{"compress", "search", "retrieve"} {
		registry[name], _ = t.Operation(name)
	}
	return registry
}

func (t *Turn) compress(ctx context.Context, raw json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Indices  []int    `json:"indices"`
		Refs     []string `json:"refs"`
		MinBytes int      `json:"min_bytes"`
		MaxBytes int      `json:"max_bytes"`
	}{MinBytes: 4096, MaxBytes: 1536}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.MinBytes < 1 || a.MaxBytes < 256 {
		return nil, errors.New("compress requires min_bytes >= 1 and max_bytes >= 256")
	}
	for _, index := range a.Indices {
		if index < 0 {
			return nil, errors.New("negative input index")
		}
	}
	r := result{Operation: "compress"}
	t.mu.RLock()
	for _, s := range t.sources {
		if err := ctx.Err(); err != nil {
			t.mu.RUnlock()
			return nil, err
		}
		if s.kind != "tool" || s.ref == "" || len(s.text) < a.MinBytes || len(s.text) <= a.MaxBytes {
			continue
		}
		if (a.Indices != nil || a.Refs != nil) && !slices.Contains(a.Indices, s.index) && !slices.Contains(a.Refs, s.ref) {
			continue
		}
		text := shorten(s.text, s.ref, a.MaxBytes)
		if len(text) < len(s.text) {
			r.Replacements = append(r.Replacements, replacement{s.index, s.ref, text})
		}
	}
	t.mu.RUnlock()
	return t.issue(&r)
}

func isToolExcerpt(text string) bool {
	rest, ok := strings.CutPrefix(text, toolHeader)
	if !ok {
		return false
	}
	ref, body, ok := strings.Cut(rest, "]\n")
	return ok && ref != "" && !strings.ContainsRune(ref, '\n') && strings.Contains(body, gap)
}

func shorten(text, ref string, limit int) string {
	header := toolHeader + ref + "]\n"
	available := limit - len(header) - 2*len(gap)
	if available < 16 {
		return text
	}
	head := prefix(text, available/3)
	tail := suffix(text, available/3)
	middle := text[len(head) : len(text)-len(tail)]
	// Only include complete diagnostic lines from the omitted range. Label
	// each gap so separated excerpts never read as a contiguous statement.
	var diagnostics strings.Builder
	budget := available - len(head) - len(tail)
	_, middle, _ = strings.Cut(middle, "\n")
	for len(middle) > 0 {
		line, rest, complete := strings.Cut(middle, "\n")
		if !complete {
			break
		}
		middle = rest
		if len(line) == 0 || len(line)+len(gap) > budget {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error") || strings.Contains(lower, "fail") || strings.Contains(lower, "panic") || strings.Contains(lower, "exception") || strings.Contains(lower, "fatal") {
			diagnostics.WriteString(gap)
			diagnostics.WriteString(line)
			budget -= len(gap) + len(line)
		}
	}
	if diagnostics.Len() == 0 {
		available = limit - len(header) - len(gap)
		head = prefix(text, available/2)
		tail = suffix(text, available-len(head))
	}
	return header + head + diagnostics.String() + gap + tail
}

func (t *Turn) search(ctx context.Context, raw json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}{Limit: 5}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Limit < 1 || a.Limit > 20 {
		return nil, errors.New("search limit must be 1–20")
	}
	if t.store == nil {
		return nil, errors.New("search requires an archive")
	}
	if strings.TrimSpace(a.Query) == "" {
		a.Query = t.question
	}
	r := result{Operation: "search"}
	if strings.TrimSpace(a.Query) != "" {
		hits, err := t.store.Search(ctx, t.session, a.Query, a.Limit)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			h.Snippet = prefix(h.Snippet, 512)
			r.Hits = append(r.Hits, h)
		}
	}
	return t.issue(&r)
}

func (t *Turn) retrieve(ctx context.Context, raw json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Ref      string `json:"ref"`
		Limit    int    `json:"limit"`
		MaxBytes int    `json:"max_bytes"`
	}{Limit: 3, MaxBytes: 8192}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Limit < 1 || a.Limit > 20 || a.MaxBytes < 1 || a.MaxBytes > maxRecallBytes {
		return nil, errors.New("retrieve limit must be 1–20 and max_bytes must be 1–16384")
	}
	if t.store == nil {
		return nil, errors.New("retrieve requires an archive")
	}
	r := result{Operation: "retrieve"}
	var refs []string
	if a.Ref != "" {
		refs = []string{a.Ref}
	} else {
		hasSearch := false
		for _, dep := range t.orderedResults(inputs) {
			if dep.Operation == "search" {
				hasSearch = true
				for _, h := range dep.Hits {
					refs = append(refs, h.Ref)
				}
			}
		}
		if !hasSearch {
			return nil, errors.New("retrieve requires ref or a search dependency")
		}
	}
	seen := make(map[string]bool)
	remaining := a.MaxBytes
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		entry, err := t.store.Get(ctx, t.session, ref)
		if err != nil {
			if a.Ref == "" && errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("retrieve %q: %w", ref, err)
		}
		text := prefix(entry.Text, remaining)
		if text != "" {
			r.Entries = append(r.Entries, excerpt{ref, entry.Kind, text, len(text) < len(entry.Text)})
		}
		remaining -= len(text)
		if remaining == 0 || len(r.Entries) >= a.Limit {
			break
		}
	}
	return t.issue(&r)
}
