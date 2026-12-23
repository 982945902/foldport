package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/workflow"
)

var Search = pluginrt.Plugin{
	ID: "search", API: pluginrt.APIVersion, Requires: []string{scoped.Service}, Optional: []string{"archive.retrieve", "jev.native", rerankService, sharingService}, Setup: mountSearch,
}

func mountSearch(h pluginrt.Host, raw json.RawMessage) error {
	a, err := scoped.Resolve(h)
	if err != nil {
		return err
	}
	rank, _ := h.Service(rerankService).(*reranker)
	if err := registerOperation(h, raw, a, "recall.search", "Search this session's archive. query defaults to the latest user text; limit defaults to 5 (1–20). Returns ranked hits with refs and short snippets. A retrieve node can consume hits using needs. Rerankers receive {operation, hits:[{ref,kind,snippet},...]} and can emit an ordered refs array for recall.retrieve. Empty searches omit hits.", rank.search); err != nil {
		return err
	}
	tool := pluginrt.Tool{Name: "foldport_search", Description: "Search conversation archives for original evidence and matching excerpts. Enclose a phrase or path in double quotes for an exact match. Omit ref for conversation search. Only set ref to an exact returned archive ID, never a path. This searches one entry for a case-insensitive literal with 1-based lines and 0-based UTF-8 byte offsets. To read a hit, use original_ref when present, otherwise use ref. source=summary_only means the original is unavailable. No matches returns an empty list with a separate notice.", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":1},"ref":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1,"maximum":100}},"required":["query"],"additionalProperties":false}`), Target: "archive.search.tool"}
	if err := registerTool(h, a, tool, rank.searchTool); err != nil {
		return err
	}
	if err := registerTool(h, a, pluginrt.Tool{
		Name: "foldport_search_batch", Target: "archive.search.batch",
		Description: "Search this conversation for up to 8 independent queries. Each item takes query and optional limit. Omit ref for conversation search. To search one entry, copy its original_ref or ref exactly. Never put a path or / in ref. Results follow item order with hits or errors. max_bytes caps combined hit arrays, default 16 KiB. truncated indicates omitted hits.",
		InputSchema: batchSchema(archiveQuerySchema),
	}, rank.searchArchiveBatch); err != nil {
		return err
	}
	if err := registerFoldInventory(h, a); err != nil {
		return err
	}
	if err := endpoint(h, a, "archive.search", rank.searchGET); err != nil {
		return err
	}
	if h.Service("archive.retrieve") == nil {
		return nil
	}
	if err := h.Graph("recall.lookup", pluginrt.Graph{Nodes: workflow.Graph{{ID: "search", Op: "recall.search"}, {ID: "retrieve", Op: "recall.retrieve", Needs: []string{"search"}}}, Output: "retrieve"}); err != nil {
		return err
	}
	native := h.Service("jev.native") != nil
	if err := registerTool(h, a, pluginrt.Tool{Name: "search_context", Description: "Search conversation archives for original evidence, folds, and summaries. To read a hit, use original_ref when present, otherwise use ref. source=summary_only means the original is unavailable.", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1}},"required":["query"],"additionalProperties":false}`), Target: "archive.search.context"}, func(ctx context.Context, store *archive.Store, c *pluginrt.Call, args json.RawMessage) (any, error) {
		return rank.searchContext(ctx, store, c, args, native)
	}); err != nil {
		return err
	}
	return registerTool(h, a, pluginrt.Tool{
		Name: "search_context_batch", Target: "archive.search.context.batch",
		Description: "Search this conversation's original evidence, folds, and summaries for up to 8 independent queries. Each item accepts query and limit. Use original_ref when available. Results follow item order and contain hits or an item error. max_bytes caps combined hit arrays, default 16 KiB. truncated indicates omitted hits.",
		InputSchema: batchSchema(contextQuerySchema),
	}, rank.searchContextBatch(native))
}

type queryArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

func (rank *reranker) searchContext(ctx context.Context, store *archive.Store, c *pluginrt.Call, args json.RawMessage, native bool) ([]archive.ContextHit, error) {
	a := queryArgs{Limit: 5}
	if err := pluginrt.Decode(args, &a); err != nil {
		return nil, err
	}
	hits, err := store.SearchContext(ctx, c.Session, a.Query, a.Limit, native && c.Header.Get("X-Foldport-Jev-Ccr") == "1")
	if err != nil {
		return nil, err
	}
	return rerankHits(ctx, rank, a.Query, hits, func(hit archive.ContextHit) string { return hit.Snippet })
}

func validQuery(query string) bool {
	n := len(strings.Fields(query))
	return len(query) <= 8192 && n >= 1 && n <= 32
}

func (rank *reranker) searchGET(r *http.Request, store *archive.Store, session string) (any, error) {
	q := r.URL.Query()
	query := q.Get("q")
	if !validQuery(query) {
		return nil, pluginrt.Errorf(http.StatusBadRequest, "q must contain 1 to 32 search terms")
	}
	limit := 10
	if text := q.Get("limit"); text != "" {
		var err error
		limit, err = strconv.Atoi(text)
		if err != nil || limit < 1 || limit > 100 {
			return nil, pluginrt.Errorf(http.StatusBadRequest, "limit must be 1 to 100")
		}
	}
	return rank.archive(r.Context(), store, session, query, limit, nil)
}

type archiveSearchArgs struct {
	queryArgs
	Ref string `json:"ref"`
}

func archiveQuery(raw json.RawMessage) (archiveSearchArgs, error) {
	a := archiveSearchArgs{queryArgs: queryArgs{Limit: 10}}
	if err := pluginrt.Decode(raw, &a); err != nil {
		return a, err
	}
	if a.Limit < 1 || a.Limit > 100 {
		return a, errors.New("limit must be 1–100")
	}
	if a.Ref == "" && !validQuery(a.Query) {
		return a, errors.New("query must have 1–32 terms, limit 1–100")
	}
	return a, nil
}

func (rank *reranker) searchTool(ctx context.Context, store *archive.Store, c *pluginrt.Call, raw json.RawMessage) (any, error) {
	a, err := archiveQuery(raw)
	if err != nil {
		return nil, archiveQueryError(err)
	}
	if a.Ref != "" {
		return searchRef(ctx, store, c.Session, a)
	}
	return rank.archive(ctx, store, c.Session, a.Query, a.Limit, nil)
}

func archiveQueryError(err error) error {
	return &pluginrt.ToolInputError{Code: "invalid_search_query", Message: err.Error(),
		Recovery: &pluginrt.ToolRecovery{Action: "check_tool_schema", Tool: "foldport_search"}}
}

func searchRef(ctx context.Context, store *archive.Store, session string, a archiveSearchArgs) ([]archive.RefHit, error) {
	if strings.HasPrefix(a.Ref, "local://") {
		return nil, localArchiveRef(a.Ref)
	}
	hits, err := store.SearchRef(ctx, session, a.Ref, a.Query, a.Limit)
	if errors.Is(err, sql.ErrNoRows) {
		missing := archiveRefNotFound(store, session, a.Ref)
		if !missing.Incident && strings.HasPrefix(a.Ref, "/") {
			missing.Code = "path_as_archive_ref"
			missing.Message = "ref is an archive ID. Omit ref to search this conversation. To find a path in archived text, put it in query. For local files use grep with path."
		}
		return nil, missing
	}
	if err != nil && (len(a.Query) > 8192 || strings.TrimSpace(a.Query) == "" || strings.TrimSpace(a.Query) == `""`) {
		return nil, archiveQueryError(err)
	}
	return hits, err
}

func (rank *reranker) search(ctx context.Context, store *archive.Store, session string, t *projection.Turn, raw json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	a := queryArgs{Limit: 5}
	if err := projection.DecodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Limit < 1 || a.Limit > 20 {
		return nil, errors.New("search limit must be 1–20")
	}
	if strings.TrimSpace(a.Query) == "" {
		a.Query = t.Question()
	}
	r := projection.Result{Operation: "search"}
	if strings.TrimSpace(a.Query) != "" {
		hits, err := rank.archive(ctx, store, session, a.Query, a.Limit, t.QuestionRefs())
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			h.Snippet = projection.Prefix(h.Snippet, 512)
			r.Hits = append(r.Hits, h)
		}
	}
	return t.Issue(&r)
}
