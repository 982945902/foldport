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
		return workflow.Operation{Description: "Shorten archived function_call_output strings. Optional indices (input array positions) and refs select matching outputs, default all. min_bytes (default 4096, positive) is the original size threshold. max_bytes (default 1536, minimum 256) includes the reference. strategy defaults to auto: json samples records from a collection, diff keeps paths, hunks and changes, log keeps diagnostic and unusual line patterns, and text keeps the beginning and end. Unrecognized content uses text. Retrieve the ref for the exact original.", Run: t.compress}, true
	case "search":
		return workflow.Operation{Description: "Search this session's archive. query defaults to the latest user text; limit defaults to 5 (1–20). Returns ranked hits with refs and short snippets. A retrieve node can consume hits using needs.", Run: t.search}, true
	case "retrieve":
		return workflow.Operation{Description: "Read original text from this session's archive. Supply ref or use hits from search nodes listed in needs. limit defaults to 3 (1–20). max_bytes defaults to 8192 (1–16384) across all text excerpts. Partial excerpts are labeled.", Run: t.retrieve}, true
	case "expand":
		return workflow.Operation{Description: "Restore one visible history block in its original position for this request. Supply ref from history_blocks and optionally index to distinguish repeated occurrences. max_bytes defaults to 32768 (up to 262144). A block that cannot fit stays folded. Use search and retrieve for a small fact.", Run: t.expand}, true
	default:
		return workflow.Operation{}, false
	}
}

func (t *Turn) Operations() workflow.Registry {
	registry := make(workflow.Registry, 4)
	for _, name := range [...]string{"compress", "search", "retrieve", "expand"} {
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
		Strategy string   `json:"strategy"`
	}{MinBytes: 4096, MaxBytes: 1536, Strategy: "auto"}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.MinBytes < 1 || a.MaxBytes < 256 {
		return nil, errors.New("compress requires min_bytes >= 1 and max_bytes >= 256")
	}
	switch a.Strategy {
	case "auto", "json", "diff", "log", "text":
	default:
		return nil, errors.New("compress strategy must be auto, json, diff, log, or text")
	}
	for _, index := range a.Indices {
		if index < 0 {
			return nil, errors.New("negative input index")
		}
	}
	r := result{Operation: "compress"}
	if t.keepToolOutputs {
		return t.issue(&r)
	}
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
		text := shorten(s.text, s.ref, a.MaxBytes, a.Strategy)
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
	if !ok || ref == "" || strings.ContainsRune(ref, '\n') {
		return false
	}
	return strings.Contains(body, gap) || strings.HasPrefix(body, jsonSample) || strings.HasPrefix(body, diffSample) || strings.HasPrefix(body, logSample)
}

func shorten(text, ref string, limit int, strategy string) string {
	header := toolHeader + ref + "]\n"
	budget := limit - len(header)
	if len(text) <= limit || budget < len(gap)+16 {
		return text
	}
	if out := sampleToolOutput(text, strategy, budget); out != "" {
		return header + out
	}
	available := budget - len(gap)
	head := prefix(text, available/2)
	return header + head + gap + suffix(text, available-len(head))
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
		hits, err := t.store.SearchOmitting(ctx, t.session, a.Query, a.Limit, t.questionRefs())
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
