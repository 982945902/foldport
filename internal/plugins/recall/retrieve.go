package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/workflow"
)

var Retrieve = pluginrt.Plugin{ID: "retrieve", API: pluginrt.APIVersion, Requires: []string{scoped.Service}, Optional: []string{sharingService}, Provides: []string{"archive.retrieve"}, Setup: func(h pluginrt.Host, raw json.RawMessage) error {
	a, err := scoped.Resolve(h)
	if err != nil {
		return err
	}
	if err := registerOperation(h, raw, a, "recall.retrieve", "Read stored text from this session's archive. Supply ref or use hits from search nodes listed in needs. limit defaults to 3 (1–20). max_bytes defaults to 8192 (1–16384) across all text excerpts. Upstream excerpts and byte-limited excerpts are labeled partial. A reranker may read hits[].ref from recall.search and return {\"refs\":[\"ref\",...]} in its preferred order as a direct dependency. Retrieval resolves those refs in this conversation. Returns entries with ref, kind, text and optional partial.", retrieve); err != nil {
		return err
	}
	if err := h.Provide("archive.retrieve", true); err != nil {
		return err
	}
	if err := registerTool(h, a, pluginrt.Tool{Name: "foldport_retrieve", Description: "Read stored content using its exact case-sensitive Foldport ref from this conversation. Use read for local:// artifacts. Omit offset for the first page and follow next_call through the last page. Offsets and total_bytes describe stored UTF-8 bytes. When upstream_incomplete is true, use the source recovery instructions in the stored receipt for full coverage.", InputSchema: json.RawMessage(pageSchema), Target: "archive.retrieve.page"}, readPage("")); err != nil {
		return err
	}
	if err := registerTool(h, a, pluginrt.Tool{
		Name: "foldport_retrieve_batch", Target: "archive.retrieve.batch",
		Description: "Read one page from each of up to 8 exact archive refs in this conversation. Each item accepts ref, offset, and max_bytes. Results follow item order and contain a page or an item error. The outer max_bytes caps all page text, default 16 KiB. Follow each next_call to the end of the stored content. When upstream_incomplete is true, the stored content is an upstream excerpt.",
		InputSchema: batchSchema(pageSchema),
	}, retrieveBatch); err != nil {
		return err
	}
	if err := registerMemoryEvidence(h, a); err != nil {
		return err
	}
	return endpoint(h, a, "archive.get", byRef(func(ctx context.Context, store *archive.Store, session, ref string) (any, error) {
		entry, err := store.Get(ctx, session, ref)
		return struct {
			archive.Entry
			UpstreamIncomplete bool `json:"upstream_incomplete,omitempty"`
		}{entry, archive.ArchivedToolIncomplete(entry.Kind, entry.Text)}, err
	}))
}}

func retrieve(ctx context.Context, store *archive.Store, session string, t *projection.Turn, raw json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Ref      string `json:"ref"`
		Limit    int    `json:"limit"`
		MaxBytes int    `json:"max_bytes"`
	}{Limit: 3, MaxBytes: 8192}
	if err := projection.DecodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Limit < 1 || a.Limit > 20 || a.MaxBytes < 1 || a.MaxBytes > projection.MaxRecallBytes {
		return nil, errors.New("retrieve limit must be 1–20 and max_bytes must be 1–16384")
	}
	r := projection.Result{Operation: "retrieve"}
	var refs []string
	if a.Ref != "" {
		refs = []string{a.Ref}
	} else {
		var ok bool
		refs, ok = dependencyRefs(t, inputs)
		if !ok {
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
		entry, err := store.Get(ctx, session, ref)
		if err != nil {
			if a.Ref == "" && errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("retrieve %q: %w", ref, err)
		}
		text := projection.Prefix(entry.Text, remaining)
		if text != "" {
			r.Entries = append(r.Entries, projection.Excerpt{Ref: ref, Kind: entry.Kind, Text: text, Partial: len(text) < len(entry.Text) || archive.ArchivedToolIncomplete(entry.Kind, entry.Text)})
		}
		remaining -= len(text)
		if remaining == 0 || len(r.Entries) >= a.Limit {
			break
		}
	}
	return t.Issue(&r)
}

// A portable ranker only selects refs. Candidate text, scope and mutations
// are never taken from its output. Direct search hits also require provenance.
func dependencyRefs(t *projection.Turn, inputs workflow.Inputs) ([]string, bool) {
	var refs []string
	var found bool
	for _, id := range slices.Sorted(maps.Keys(inputs)) {
		raw := inputs[id]
		if dep := t.Issued(raw); dep != nil {
			if dep.Operation == "search" {
				found = true
				for _, h := range dep.Hits {
					refs = append(refs, h.Ref)
				}
			}
			continue
		}
		var ranked struct {
			Refs []string `json:"refs"`
		}
		if json.Unmarshal(raw, &ranked) == nil && ranked.Refs != nil {
			found = true
			refs = append(refs, ranked.Refs...)
		}
	}
	return refs, found
}
