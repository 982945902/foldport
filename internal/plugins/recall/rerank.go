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
)

const (
	rerankService = "recall.evidence_ranker"
	rankPool      = 12
)

type reranker func(context.Context, string, []string) ([]float64, error)

var Rerank = pluginrt.Plugin{
	ID: "search_rerank", API: pluginrt.APIVersion, Provides: []string{rerankService},
	Setup: func(h pluginrt.Host, _ json.RawMessage) error {
		return h.Provide(rerankService, reranker(jev.ScoreEvidence))
	},
}

// Single ASCII terms cover common exact searches such as symbols and paths.
func (rank reranker) enabled(query string) bool {
	if rank == nil {
		return false
	}
	for _, r := range strings.TrimSpace(query) {
		if r > unicode.MaxASCII || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func (rank reranker) archive(ctx context.Context, store *archive.Store, session, query string, limit int, omit []string) ([]archive.Hit, error) {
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

func rerankHits[T any](ctx context.Context, rank reranker, query string, hits []T, snippet func(T) string) ([]T, error) {
	n := min(len(hits), rankPool)
	if n < 2 || !rank.enabled(query) {
		return hits, nil
	}
	passages := make([]string, n)
	for i := range passages {
		passages[i] = snippet(hits[i])
	}
	start := time.Now()
	call, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	scores, err := rank(call, query, passages)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil || call.Err() != nil {
		slog.InfoContext(ctx, "foldport search rerank", "result", "lexical_fallback", "candidates", n, "elapsed", time.Since(start))
		return hits, nil
	}
	slog.InfoContext(ctx, "foldport search rerank", "result", "scored", "candidates", n, "elapsed", time.Since(start))
	type scoredHit struct {
		hit   T
		score float64
	}
	pool := make([]scoredHit, n)
	for i, score := range scores {
		pool[i] = scoredHit{hits[i], score}
	}
	slices.SortStableFunc(pool, func(a, b scoredHit) int { return cmp.Compare(b.score, a.score) })
	for i, item := range pool {
		hits[i] = item.hit
	}
	return hits, nil
}
