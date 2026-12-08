package recall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
)

const (
	maxBatchItems     = 8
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
	Hits      json.RawMessage `json:"hits,omitempty"`
	Page      *archive.Page   `json:"page,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	Error     string          `json:"error,omitempty"`
}

func runBatch(ctx context.Context, raw json.RawMessage, read func(json.RawMessage, int) (batchItem, int, error)) (any, error) {
	a := struct {
		Items    []json.RawMessage `json:"items"`
		MaxBytes int               `json:"max_bytes"`
	}{MaxBytes: defaultBatchBytes}
	if err := pluginrt.Decode(raw, &a); err != nil {
		return nil, err
	}
	if len(a.Items) < 1 || len(a.Items) > maxBatchItems || a.MaxBytes < minBatchBytes || a.MaxBytes > maxBatchBytes {
		return nil, fmt.Errorf("supply 1–%d items and max_bytes %d–%d", maxBatchItems, minBatchBytes, maxBatchBytes)
	}
	out := struct {
		Results []batchItem `json:"results"`
	}{Results: make([]batchItem, len(a.Items))}
	remaining := a.MaxBytes
	for i, item := range a.Items {
		// Give each pending item a share of the budget and carry forward unused bytes.
		result, used, err := read(item, remaining/(len(a.Items)-i))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			out.Results[i].Error = err.Error()
			continue
		}
		out.Results[i] = result
		remaining -= used
	}
	return out, nil
}

type batchSearchItem func(context.Context, *reranker, *archive.Store, *pluginrt.Call, json.RawMessage, int) (batchItem, int, error)

func (rank *reranker) searchBatch(search batchSearchItem) readTool {
	return func(ctx context.Context, store *archive.Store, c *pluginrt.Call, raw json.RawMessage) (any, error) {
		limited := rank
		if rank != nil {
			budget := maxBatchReranks
			limited = &reranker{model: rank.model, remaining: &budget}
		}
		return runBatch(ctx, raw, func(item json.RawMessage, budget int) (batchItem, int, error) {
			return search(ctx, limited, store, c, item, budget)
		})
	}
}

func searchArchiveBatchItem(ctx context.Context, rank *reranker, store *archive.Store, c *pluginrt.Call, raw json.RawMessage, budget int) (batchItem, int, error) {
	hits, err := rank.searchTool(ctx, store, c, raw)
	if err != nil {
		return batchItem{}, 0, err
	}
	switch hits := hits.(type) {
	case []archive.Hit:
		return encodeBatchHits(hits, budget)
	case []archive.RefHit:
		return encodeBatchHits(hits, budget)
	default:
		return batchItem{}, 0, errors.New("unexpected archive search result")
	}
}

func searchContextBatchItem(native bool) batchSearchItem {
	return func(ctx context.Context, rank *reranker, store *archive.Store, c *pluginrt.Call, raw json.RawMessage, budget int) (batchItem, int, error) {
		hits, err := rank.searchContext(ctx, store, c, raw, native)
		if err != nil {
			return batchItem{}, 0, err
		}
		return encodeBatchHits(hits, budget)
	}
}

func encodeBatchHits[T any](hits []T, budget int) (batchItem, int, error) {
	data := json.RawMessage{'['}
	truncated := false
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
	}
	data = append(data, ']')
	return batchItem{Hits: data, Truncated: truncated}, len(data), nil
}

func retrieveBatch(ctx context.Context, store *archive.Store, c *pluginrt.Call, raw json.RawMessage) (any, error) {
	return runBatch(ctx, raw, func(item json.RawMessage, budget int) (batchItem, int, error) {
		a := pageArgs{Max: 8192}
		if err := pluginrt.Decode(item, &a); err != nil {
			return batchItem{}, 0, err
		}
		page, err := readArchivePage(ctx, store, c.Session, "", a, budget)
		if err != nil {
			return batchItem{}, 0, err
		}
		return batchItem{Page: &page}, len(page.Text), nil
	})
}
