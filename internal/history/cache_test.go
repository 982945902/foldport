package history

import (
	"testing"
	"time"
)

func TestCacheEconomicsBatchesLowReturnHistory(t *testing.T) {
	const tokens, savings = 288445, 41988
	cache := CacheEconomics{HitRate: 287279.0 / tokens, RebuildShare: 202762.0 / 247946, CachedPrice: 0.05}
	p := Policy{window: 500000, compactionBoundary: "live"}.WithCacheEconomics(cache)
	turn := []item{{user: true}}
	tool := []item{{kind: "result"}}
	now := time.Now()
	worker := &Summarizer{cfg: SummarizerConfig{BatchApply: true}}
	ready := &summaryBatch{readyAt: now.Add(-summaryBatchAge), boundary: "live"}

	if got := p.foregroundReason(0, tokens, savings, turn); got != "" {
		t.Fatalf("low-return user publication = %q", got)
	}
	if got := p.foregroundReason(0, tokens, 240000, turn); got != "savings" {
		t.Fatalf("publication after enough edits accumulate = %q", got)
	}
	if got := worker.applyReason(ready, now, p, turn, tokens, savings); got != "" {
		t.Fatalf("low-return worker publication = %q", got)
	}
	immediateWorker := &Summarizer{}
	fresh := &summaryBatch{readyAt: now, boundary: "live"}
	if got := immediateWorker.applyReason(fresh, now, p, tool, tokens, savings); got != "" {
		t.Fatalf("low-return automatic publication = %q", got)
	}
	if got := immediateWorker.applyReason(ready, now, p, tool, tokens, savings); got != "max_delay" {
		t.Fatalf("automatic publication after bounded delay = %q", got)
	}
	if got := p.foregroundReason(0, 375000, savings, tool); got != "pressure" {
		t.Fatalf("submitted fold at pressure = %q", got)
	}
	if got := worker.applyReason(fresh, now, p, tool, 375000, savings); got != "pressure" {
		t.Fatalf("worker fold at pressure = %q", got)
	}
	if got := immediateWorker.applyReason(fresh, now, p, tool, 375000, savings); got != "pressure" {
		t.Fatalf("automatic fold at pressure = %q", got)
	}
	if got := worker.applyReason(ready, now, p.WithCompactionBoundary("next"), tool, tokens, savings); got != "compaction" {
		t.Fatalf("publication at compaction = %q", got)
	}
	if got := p.foregroundReason(time.Minute, tokens, savings, tool); got != "max_delay" {
		t.Fatalf("submitted fold deadline = %q", got)
	}
	if got := p.foldBatchReason(summaryMaxDelay, tokens, savings, tool); got != "max_delay" {
		t.Fatalf("worker deadline = %q", got)
	}
	if got := p.WithCacheEconomics(CacheEconomics{}).foregroundReason(0, tokens, savings, turn); got != "savings" {
		t.Fatalf("publication without usage = %q", got)
	}
	cache.CachedPrice = 0.9
	if got := p.WithCacheEconomics(cache).foregroundReason(0, tokens, savings, turn); got != "savings" {
		t.Fatalf("publication when cached and fresh rates are close = %q", got)
	}
}
