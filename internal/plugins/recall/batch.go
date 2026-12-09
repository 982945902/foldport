package recall

import (
	"context"
	"encoding/json"
	"fmt"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
)

const (
	maxBatchItems     = archive.MaxSearchBatchItems
	defaultBatchBytes = 16 << 10
	minBatchBytes     = 1 << 10
	maxBatchBytes     = 64 << 10
	maxBatchReranks   = 2
)

const archiveQuerySchema = `{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":8192},"ref":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1,"maximum":20}},"required":["query"],"additionalProperties":false}`
const contextQuerySchema = `{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":8192},"limit":{"type":"integer","minimum":1,"maximum":20}},"required":["query"],"additionalProperties":false}`

func batchSchema(item string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"items":{"type":"array","minItems":1,"maxItems":%d,"items":%s},"max_bytes":{"type":"integer","minimum":%d,"maximum":%d,"default":%d}},"required":["items"],"additionalProperties":false}`,
		maxBatchItems, item, minBatchBytes, maxBatchBytes, defaultBatchBytes))
}

type batchItem struct {
	Hits      json.RawMessage        `json:"hits,omitempty"`
	Page      *pageResult            `json:"page,omitempty"`
	Truncated bool                   `json:"truncated,omitempty"`
	Error     string                 `json:"error,omitempty"`
	Code      string                 `json:"code,omitempty"`
	Recovery  *pluginrt.ToolRecovery `json:"recovery,omitempty"`
	TicketID  int64                  `json:"ticket_id,omitempty"`
	refs      []string
}

type batchArgs struct {
	Items    []json.RawMessage `json:"items"`
	MaxBytes int               `json:"max_bytes"`
}

func parseBatch(raw json.RawMessage) (batchArgs, error) {
	a := batchArgs{MaxBytes: defaultBatchBytes}
	if err := pluginrt.Decode(raw, &a); err != nil {
		return a, err
	}
	if len(a.Items) < 1 || len(a.Items) > maxBatchItems || a.MaxBytes < minBatchBytes || a.MaxBytes > maxBatchBytes {
		return a, fmt.Errorf("supply 1–%d items and max_bytes %d–%d", maxBatchItems, minBatchBytes, maxBatchBytes)
	}
	return a, nil
}

type batchResult struct {
	Results []batchItem `json:"results"`
}

func runBatch(ctx context.Context, c *pluginrt.Call, operation string, a batchArgs, read func(int, int) (batchItem, int, error)) (any, error) {
	out := batchResult{Results: make([]batchItem, len(a.Items))}
	failed := false
	remaining := a.MaxBytes
	for i := range a.Items {
		// Give each pending item a share of the budget and carry forward unused bytes.
		result, used, err := read(i, remaining/(len(a.Items)-i))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			failed = true
			item := &out.Results[i]
			item.Error = err.Error()
			input, ticket := c.ReportToolError(ctx, operation, err)
			item.TicketID = ticket
			if input != nil {
				item.Code, item.Recovery = input.Code, input.Recovery
			}
			continue
		}
		out.Results[i] = result
		remaining -= used
	}
	if !failed {
		c.RecordToolRecovery(ctx, operation)
	}
	return out, nil
}

func (rank *reranker) forBatch() *reranker {
	if rank == nil {
		return nil
	}
	budget := maxBatchReranks
	return &reranker{model: rank.model, remaining: &budget}
}

func (rank *reranker) searchArchiveBatch(ctx context.Context, store *archive.Store, c *pluginrt.Call, raw json.RawMessage) (any, error) {
	a, err := parseBatch(raw)
	if err != nil {
		return nil, err
	}
	var queries [maxBatchItems]archive.SearchQuery
	var items [maxBatchItems]struct {
		args  archiveSearchArgs
		index int
		err   error
	}
	n := 0
	for i, item := range a.Items {
		args, err := archiveQuery(item)
		items[i].args, items[i].index, items[i].err = args, n, err
		if err == nil && args.Ref == "" {
			pool := args.Limit
			if rank.enabled(args.Query) {
				pool = max(pool, rankPool)
			}
			queries[n] = archive.SearchQuery{Text: args.Query, Limit: pool}
			n++
		}
	}
	var results []archive.SearchResult
	var searchErr error
	if n != 0 {
		results, searchErr = store.SearchBatch(ctx, c.Session, queries[:n])
	}
	limited := rank.forBatch()
	return runBatch(ctx, c, "foldport_search_batch", a, func(i, budget int) (batchItem, int, error) {
		item := items[i]
		if item.err != nil {
			return batchItem{}, 0, archiveQueryError(item.err)
		}
		if item.args.Ref != "" {
			hits, err := searchRef(ctx, store, c.Session, item.args)
			if err != nil {
				return batchItem{}, 0, err
			}
			return encodeBatchHits(hits, budget)
		}
		if searchErr != nil {
			return batchItem{}, 0, searchErr
		}
		result := results[item.index]
		if result.Err != nil {
			return batchItem{}, 0, result.Err
		}
		hits, err := rerankHits(ctx, limited, item.args.Query, result.Hits, func(hit archive.Hit) string { return hit.Snippet })
		if err != nil {
			return batchItem{}, 0, err
		}
		return encodeBatchHits(hits[:min(len(hits), item.args.Limit)], budget)
	})
}

func (rank *reranker) searchContextBatch(native bool) readTool {
	return func(ctx context.Context, store *archive.Store, c *pluginrt.Call, raw json.RawMessage) (any, error) {
		a, err := parseBatch(raw)
		if err != nil {
			return nil, err
		}
		limited := rank.forBatch()
		return runBatch(ctx, c, "search_context_batch", a, func(i, budget int) (batchItem, int, error) {
			hits, err := limited.searchContext(ctx, store, c, a.Items[i], native)
			if err != nil {
				return batchItem{}, 0, err
			}
			return encodeBatchHits(hits, budget)
		})
	}
}

func encodeBatchHits[T any](hits []T, budget int) (batchItem, int, error) {
	data := json.RawMessage{'['}
	truncated := false
	var refs []string
	for _, hit := range hits {
		encoded, err := json.Marshal(hit)
		if err != nil {
			return batchItem{}, 0, err
		}
		if len(data)+len(encoded)+2 > budget { // room for a comma and the closing bracket
			truncated = true
			break
		}
		if len(data) > 1 {
			data = append(data, ',')
		}
		data = append(data, encoded...)
		if ref := archiveReadRef(hit); ref != "" {
			refs = append(refs, ref)
		}
	}
	data = append(data, ']')
	return batchItem{Hits: data, Truncated: truncated, refs: refs}, len(data), nil
}

func retrieveBatch(ctx context.Context, store *archive.Store, c *pluginrt.Call, raw json.RawMessage) (any, error) {
	a, err := parseBatch(raw)
	if err != nil {
		return nil, err
	}
	return runBatch(ctx, c, "foldport_retrieve_batch", a, func(i, budget int) (batchItem, int, error) {
		page := pageArgs{Max: 8192}
		if err := pluginrt.Decode(a.Items[i], &page); err != nil {
			return batchItem{}, 0, err
		}
		value, err := readArchivePage(ctx, store, c.Session, "", page, budget)
		if err != nil {
			return batchItem{}, 0, err
		}
		return batchItem{Page: &value}, len(value.Text), nil
	})
}
