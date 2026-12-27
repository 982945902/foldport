package history

import (
	"math"
	"testing"
	"time"

	"foldport/internal/archive"
)

func TestCachePaybackReplay(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		before, after         int
		cachedBefore, cached  int
		candidate, subsequent int
		wantDelta             float64
	}{
		{"PAPER 01:51", 182147, 129488, 181066, 0, 60035, 15, 119353.70},
		{"PAPER 11:06", 196104, 148515, 194611, 43904, 50222, 24, 95582.65},
		{"fold_dev 00:39", 288445, 249112, 287279, 45184, 41988, 5, 190657.25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ratio = .05
			cost := func(input, cached int) float64 { return float64(input-cached) + ratio*float64(cached) }
			if delta := cost(tc.after, tc.cached) - cost(tc.before, tc.cachedBefore); math.Abs(delta-tc.wantDelta) > .01 {
				t.Fatalf("measured input cost delta = %.2f, want %.2f", delta, tc.wantDelta)
			}
			retained := tc.cachedBefore - (tc.before - tc.after)
			hit := float64(tc.cachedBefore) / float64(tc.before)
			c := CacheEconomics{Active: true, Price: CachePrice{ratio, "fixture", true}, HitKnown: true,
				RebuildKnown: true, HitRate: hit, WarmHitRate: hit, RebuildShare: float64(retained-tc.cached) / float64(retained),
				FutureRequests: float64(tc.subsequent)}
			d := c.decision(tc.before, tc.candidate)
			if !d.deferApply || d.reason != "slow_payback" || d.payback <= c.FutureRequests {
				t.Fatalf("short replay horizon should defer: %+v", d)
			}
			c.FutureRequests = math.Ceil(d.payback)
			if d := c.decision(tc.before, tc.candidate); d.deferApply {
				t.Fatalf("measured continuation horizon covers rebuild: %+v", d)
			}
			c.FutureRequests = float64(tc.subsequent)
			c.Price.Ratio = .8
			if d := c.decision(tc.before, tc.candidate); d.deferApply {
				t.Fatalf("higher cached-input price improves payback: %+v", d)
			}
			c.Price.Ratio = 0
			if d := c.decision(tc.before, tc.candidate); !d.deferApply || !d.paybackUnbounded {
				t.Fatalf("free cached input should defer this rewrite: %+v", d)
			}
		})
	}
}

func TestCacheSharedRewriteStartsAtAppliedSubmission(t *testing.T) {
	applied := []archive.FoldView{{First: 4}, {First: 12, SubmittedAt: time.Unix(1000, 0)}}
	for _, tc := range []struct {
		name  string
		folds []archive.FoldView
		want  bool
	}{
		{"later worker folds", []archive.FoldView{{First: 18}, {First: 14}}, true},
		{"earlier fold in unsorted worker batch", []archive.FoldView{{First: 18}, {First: 10}}, false},
		{"no worker folds", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (summaryProjection{folds: tc.folds}).sharesSubmittedRewrite(applied); got != tc.want {
				t.Fatalf("shared rewrite = %t, want %t", got, tc.want)
			}
		})
	}
}
func TestCachePublicationPriorities(t *testing.T) {
	const tokens, savings = 196104, 50222
	now := time.Unix(1000, 0)
	warm := CacheEconomics{Active: true, Price: CachePrice{.05, "fixture", true}, HitKnown: true,
		HitRate: .99, WarmHitRate: .99, RebuildShare: 1, FutureRequests: 3}
	unknown := CacheEconomics{Active: true, Price: warm.Price, RebuildShare: 1}
	cold := CacheEconomics{Active: true, HitKnown: true}
	items := []item{{kind: "result"}}
	for _, tc := range []struct {
		name                      string
		cache                     CacheEconomics
		age                       time.Duration
		window                    int
		boundary                  string
		foreground, worker, batch string
	}{
		{"warm", warm, 0, 500000, "live", "", "", ""},
		{"minute deadline", warm, time.Minute, 500000, "live", "", "", ""},
		{"batch deadline", warm, summaryMaxDelay, 500000, "live", "", "", ""},
		{"cold start", unknown, summaryMaxDelay, 500000, "live", "", "", ""},
		{"observed miss", cold, summaryMaxDelay, 500000, "live", "max_delay", "immediate", "max_delay"},
		{"measured idle cold", CacheEconomics{Active: true, IdleCold: true}, 0, 500000, "live", "idle_cold", "immediate", "idle_cold"},
		{"measured idle cold under pressure", CacheEconomics{Active: true, IdleCold: true}, 0, 250000, "live", "pressure", "pressure", "pressure"},
		{"measured idle cold after compaction", CacheEconomics{Active: true, IdleCold: true, Compacted: true}, 0, 500000, "next", "compaction", "compaction", "compaction"},
		{"pressure", unknown, 0, 250000, "live", "pressure", "pressure", "pressure"},
		{"exact pressure threshold", unknown, 0, 261472, "live", "pressure", "pressure", "pressure"},
		{"before pressure threshold", unknown, 0, 261474, "live", "", "", ""},
		{"new boundary", CacheEconomics{Active: true, Compacted: true}, 0, 500000, "next", "compaction", "compaction", "compaction"},
		{"persisted worker boundary", unknown, 0, 500000, "next", "", "compaction", "compaction"},
		{"outside measured scope", CacheEconomics{}, time.Minute, 500000, "live", "max_delay", "immediate", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Policy{window: tc.window, compactionBoundary: tc.boundary}.WithCacheEconomics(tc.cache)
			ready := &summaryBatch{readyAt: now.Add(-tc.age), boundary: "live"}
			worker := &Summarizer{}
			batched := &Summarizer{cfg: SummarizerConfig{BatchApply: true}}
			if got := p.foregroundReason(tc.age, tokens, savings, items); got != tc.foreground {
				t.Fatalf("foreground reason %q, want %q", got, tc.foreground)
			}
			if got := worker.applyReason(ready, now, p, items, tokens, savings); got != tc.worker {
				t.Fatalf("worker reason %q, want %q", got, tc.worker)
			}
			if got := batched.applyReason(ready, now, p, items, tokens, savings); got != tc.batch {
				t.Fatalf("batched reason %q, want %q", got, tc.batch)
			}
		})
	}
	missingPrice := warm
	missingPrice.Price = CachePrice{Source: "unavailable"}
	if d := missingPrice.decision(tokens, savings); d.reason != "unknown_price" || !d.deferApply {
		t.Fatalf("unknown price should stay visible: %+v", d)
	}
	missingPrice.HitRate = .1
	if d := missingPrice.decision(tokens, savings); d.reason != "no_retained_cache" || d.deferApply {
		t.Fatalf("no retained cache makes even the worst price safe: %+v", d)
	}
	unknown.Price = CachePrice{Ratio: 1, Source: "fixture", Known: true}
	if d := unknown.decision(tokens, savings); d.reason != "no_cache_discount" || d.deferApply {
		t.Fatalf("equal input prices make cache usage irrelevant: %+v", d)
	}
}
