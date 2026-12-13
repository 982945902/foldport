package recall

import (
	"context"
	"encoding/json"
	"errors"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/scoped"
)

func registerFoldInventory(h pluginrt.Host, a *scoped.Archive) error {
	return registerTool(h, a, pluginrt.Tool{
		Name:        "foldport_list_folds",
		Description: "List archived folds and topics in this conversation. Omit cursor for the first page. For later pages copy next_cursor exactly, never a page number or offset. Use foldport_expand on native refs and foldport_retrieve on imported refs or their original_ref.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":50,"default":20},"cursor":{"type":"string","minLength":1,"maxLength":19}},"additionalProperties":false}`),
		Target:      "archive.folds.list",
	}, listFolds)
}

func listFolds(ctx context.Context, store *archive.Store, c *pluginrt.Call, args json.RawMessage) (any, error) {
	a := struct {
		Limit  int    `json:"limit"`
		Cursor string `json:"cursor"`
	}{Limit: 20}
	if err := pluginrt.Decode(args, &a); err != nil {
		return nil, err
	}
	page, err := store.ListFolds(ctx, c.Session, a.Cursor, a.Limit)
	if errors.Is(err, archive.ErrFoldCursor) {
		return nil, &pluginrt.ToolInputError{Code: "invalid_fold_cursor", Message: err.Error(),
			Recovery: &pluginrt.ToolRecovery{Action: "restart_pagination", Tool: "foldport_list_folds", Arguments: map[string]any{"limit": a.Limit}}}
	}
	return page, err
}
