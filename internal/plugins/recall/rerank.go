package recall

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"foldport/internal/archive"
	"foldport/internal/jev"
	"foldport/internal/pluginrt"
	"foldport/internal/provider"
)

const (
	rerankService = "recall.evidence_ranker"
	rankPool      = 12
)

type reranker struct {
	model     provider.Model
	remaining *int // set only on the copy used for a sequential batch
}

var Rerank = pluginrt.Plugin{
	ID: "search_rerank", API: pluginrt.APIVersion, Provides: []string{rerankService},
	Setup: func(h pluginrt.Host, raw json.RawMessage) error {
		var cfg struct {
			ModelRef string `json:"model_ref"`
		}
		if err := pluginrt.Decode(raw, &cfg); err != nil {
			return err
		}
		model, err := h.Providers().Model(cfg.ModelRef, provider.SystemOne)
		if err != nil {
			return err
		}
		rank := &reranker{model: model}
		if err := h.Provide(rerankService, rank); err != nil {
			return err
		}
		return h.Endpoint("recall.memory_rank", rank.memoryEndpoint)
	},
}

// Single ASCII terms cover common exact searches such as symbols and paths.
func (rank *reranker) enabled(query string) bool {
	if rank == nil || rank.remaining != nil && *rank.remaining == 0 {
		return false
	}
	for _, r := range strings.TrimSpace(query) {
		if r > unicode.MaxASCII || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func (rank *reranker) archive(ctx context.Context, store *archive.Store, session, query string, limit int, omit []string) ([]archive.Hit, error) {
	pool := limit
	if rank.enabled(query) {
		pool = max(pool, rankPool)
	}
	hits, err := store.SearchOmitting(ctx, session, query, pool, omit)
	if err != nil {
		return nil, err
	}
	hits, err = rerankHits(ctx, rank, query, hits, func(hit archive.Hit) string { return hit.Snippet })
	return hits[:min(len(hits), limit)], err
}

func rerankHits[T archive.Hit | archive.ContextHit](ctx context.Context, rank *reranker, query string, hits []T, snippet func(T) string) ([]T, error) {
	if !rank.enabled(query) {
		return hits, nil
	}
	// These receipts matched using their linked call and interpretation. The
	// model only sees the receipt text, so preserve the evidence already found.
	candidates := hits[:min(len(hits), rankPool)]
	for len(candidates) > 0 {
		var matched bool
		switch hit := any(candidates[0]).(type) {
		case archive.Hit:
			matched = hit.ContextMatch
		case archive.ContextHit:
			matched = hit.ContextMatch
		}
		if !matched {
			break
		}
		candidates = candidates[1:]
	}
	n := len(candidates)
	if n < 2 {
		return hits, nil
	}
	if rank.remaining != nil {
		*rank.remaining -= 1
	}
	passages := make([]string, n)
	for i := range passages {
		passages[i] = snippet(candidates[i])
	}
	start := time.Now()
	call, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	scores, err := jev.ScoreEvidence(call, rank.model, query, passages)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil || call.Err() != nil {
		slog.InfoContext(ctx, "foldport search rerank", "provider", rank.model.Provider, "model", rank.model.ID, "result", "lexical_fallback", "candidates", n, "elapsed", time.Since(start), "error", err)
		return hits, nil
	}
	slog.InfoContext(ctx, "foldport search rerank", "provider", rank.model.Provider, "model", rank.model.ID, "result", "scored", "candidates", n, "elapsed", time.Since(start))
	type scoredHit struct {
		hit   T
		score float64
	}
	pool := make([]scoredHit, n)
	for i, score := range scores {
		pool[i] = scoredHit{candidates[i], score}
	}
	slices.SortStableFunc(pool, func(a, b scoredHit) int { return cmp.Compare(b.score, a.score) })
	for i, item := range pool {
		candidates[i] = item.hit
	}
	return hits, nil
}
