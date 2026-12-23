package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"foldport/internal/archive"
	"foldport/internal/history"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/workflow"
)

var Expand = pluginrt.Plugin{ID: "expand", API: pluginrt.APIVersion, Requires: []string{scoped.Service}, Optional: []string{sharingService}, Provides: []string{"archive.expand"}, Setup: func(h pluginrt.Host, raw json.RawMessage) error {
	a, err := scoped.Resolve(h)
	if err != nil {
		return err
	}
	if err := registerOperation(h, raw, a, "history.expand", "Restore one visible history block in its original position for this request. Supply ref from history_blocks and optionally index to distinguish repeated occurrences. max_bytes defaults to 32768 (up to 262144). A block that cannot fit stays folded. Use search and retrieve for a small fact.", expand); err != nil {
		return err
	}
	if err := h.Provide("archive.expand", true); err != nil {
		return err
	}
	if err := registerTool(h, a, pluginrt.Tool{Name: "foldport_expand", Description: "Read ordered Responses items from a folded history block in this conversation. Use foldport_retrieve for tool outputs and other archive refs. Follow next_call and concatenate the returned text to obtain the original JSON array.", InputSchema: json.RawMessage(pageSchema), Target: "archive.expand.page"}, readPage(history.BlockKind)); err != nil {
		return err
	}
	return endpoint(h, a, "history.original", byRef(func(ctx context.Context, store *archive.Store, session, ref string) (any, error) {
		items, err := history.Expand(ctx, store, session, ref)
		return struct {
			Ref   string            `json:"ref"`
			Items []json.RawMessage `json:"items"`
		}{ref, items}, err
	}))
}}

func expand(ctx context.Context, store *archive.Store, session string, t *projection.Turn, raw json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Ref      string `json:"ref"`
		Index    *int   `json:"index"`
		MaxBytes int    `json:"max_bytes"`
	}{MaxBytes: 32768}
	if err := projection.DecodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Ref == "" || a.MaxBytes < 4 || a.MaxBytes > 262144 {
		return nil, errors.New("expand requires an archive, a visible ref and max_bytes 4–262144")
	}
	index := -1
	for b := range t.Blocks {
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
	p, err := store.ReadPage(ctx, session, a.Ref, 0, a.MaxBytes)
	if err != nil {
		return nil, err
	}
	if p.Kind != history.BlockKind {
		return nil, sql.ErrNoRows
	}
	x := &projection.Expansion{Index: index, Ref: a.Ref, Bytes: p.Total}
	if p.Next != 0 {
		x.Skipped = "max_bytes"
	} else if err := json.Unmarshal([]byte(p.Text), &x.Items); err != nil {
		return nil, err
	}
	return t.Issue(&projection.Result{Operation: "expand", Expansion: x})
}
