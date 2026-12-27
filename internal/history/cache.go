package history

import (
	"context"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"foldport/internal/ompwire"
	"foldport/internal/provider"
)

// CachePrice is the price of cached input relative to fresh input.
type CachePrice struct {
	Ratio  float64
	Source string
	Known  bool
}

// CacheEconomics describes observations scoped to one model and history branch.
// FutureRequests counts expected continuations after the current request.
type CacheEconomics struct {
	Active, Compacted      bool
	Price                  CachePrice
	HitKnown, RebuildKnown bool
	HitRate, WarmHitRate   float64
	RebuildShare           float64
	FutureRequests         float64
	ContinuationSamples    int
	IdleCold               bool
	IdleMisses              int
	IdleShortHits          int
	IdleLongHits           int
	Reviewer               provider.Model
	ReviewRetryAt          *atomic.Int64
	review                 *string
}

// WithCacheEconomics supplies observations for below-pressure publication.
func (p Policy) WithCacheEconomics(cache CacheEconomics) Policy {
	if cache.Reviewer.ID != "" {
		cache.review = new(string)
	}
	p.cache = cache
	return p
}

type cacheDecision struct {
	reason                    string
	deferApply                bool
	rebuild, savings, payback float64
	paybackUnbounded          bool
}

func (c CacheEconomics) decision(tokens, savings int) cacheDecision {
	switch {
	case !c.Active || tokens <= 0 || savings <= 0 || savings >= tokens:
		return cacheDecision{reason: "not_applicable"}
	case c.IdleCold:
		return cacheDecision{reason: "idle_cold", savings: float64(savings)}
	case c.HitKnown && c.HitRate == 0:
		return cacheDecision{reason: "cold_prefix", savings: float64(savings)}
	case c.HitKnown && float64(tokens)*c.HitRate <= float64(savings):
		return cacheDecision{reason: "no_retained_cache"}
	case !c.Price.Known || c.Price.Ratio < 0 || c.Price.Ratio > 1 || math.IsNaN(c.Price.Ratio):
		return cacheDecision{reason: "unknown_price", deferApply: true}
	case c.Price.Ratio == 1:
		return cacheDecision{reason: "no_cache_discount", savings: float64(savings)}
	case !c.HitKnown:
		return cacheDecision{reason: "unknown_prefix", deferApply: true}
	}

	// History folds remove old prefix tokens, which are more likely to be
	// cached than the new tail. Price any tokens beyond that prefix as fresh.
	discount := 1 - c.Price.Ratio
	removed := float64(savings)
	currentCached := float64(tokens) * c.HitRate
	firstSavings := removed - min(removed, currentCached)*discount
	laterSavings := removed - min(removed, float64(tokens)*c.WarmHitRate)*discount
	retained := max(0, currentCached-removed)
	rebuild := retained * c.RebuildShare * discount
	benefit := firstSavings + c.FutureRequests*laterSavings
	decision := cacheDecision{reason: "pays_back", rebuild: rebuild, savings: benefit}
	if laterSavings > 0 {
		decision.payback = max(0, rebuild-firstSavings) / laterSavings
	}
	if rebuild > benefit {
		decision.reason = "slow_payback"
		decision.deferApply = true
		decision.paybackUnbounded = laterSavings == 0
	}
	return decision
}

// A reviewer can veto a speculative continuation, never override a local deferral.
func (p *Policy) reviewCache(ctx context.Context, reason string, tokens, saved int, items []item) string {
	c := &p.cache
	if reason == "" || reason == "pressure" || reason == "compaction" || c.Reviewer.ID == "" {
		return reason
	}
	d := c.decision(tokens, saved)
	if d.rebuild < 25000 || d.payback <= 0 || d.deferApply {
		return reason
	}
	if *c.review == "" {
		if c.ReviewRetryAt != nil {
			now := time.Now().UnixMilli()
			previous := c.ReviewRetryAt.Load()
			if previous > now || !c.ReviewRetryAt.CompareAndSwap(previous, now+60000) {
				*c.review = "backoff"
				return reason
			}
		}
		state := map[string]any{"forecast": c.FutureRequests, "required": math.Ceil(d.payback), "samples": c.ContinuationSamples, "tool_continuation": toolContinuation(items), "new_user_turn": newUserTurn(items)}
		if p.Memory != nil {
			state["open_work"] = p.Memory.Kinds&ompwire.Open != 0
			state["milestone"] = p.Memory.Kinds&ompwire.Milestone != 0
		}
		var reply struct {
			Answers map[string]struct {
				Type, Choice string
				Confidence   float64
			}
		}
		question := map[string]any{"type": "choice", "instructions": "Based on these aggregate workflow signals only, is the task likely to stop before the required number of follow-up requests? Do not assume the past run will repeat. Choose uncertain without strong evidence.", "criteria": map[string]string{"short": "Strong signals the run will end too early", "continue": "Continued work is likely", "uncertain": "Insufficient evidence"}}
		ctx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
		defer cancel()
		*c.review = "unavailable"
		if err := c.Reviewer.PostJSON(ctx, map[string]any{"model": c.Reviewer.ID, "state": state, "questions": map[string]any{"duration": question}}, 4096, &reply); err == nil {
			a := reply.Answers["duration"]
			if a.Type == "choice" && a.Confidence >= 0 && a.Confidence <= 1 {
				*c.review = "uncertain"
				if c.ReviewRetryAt != nil {
					c.ReviewRetryAt.Store(0)
				}
				if a.Confidence >= .9 && (a.Choice == "short" || a.Choice == "continue") {
					*c.review = a.Choice
				}
			}
		}
	}
	if *c.review == "short" {
		return ""
	}
	return reason
}

func (p Policy) logCacheDecision(ctx context.Context, session, publication, reason string, tokens, savings int) {
	c := p.cache
	if !c.Active {
		return
	}
	d := c.decision(tokens, savings)
	review := "skipped"
	if c.review != nil && *c.review != "" {
		review = *c.review
	}
	slog.InfoContext(ctx, "foldport history cache decision", "session", session, "request_id", p.offerTrace.RequestID,
		"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "publication", publication,
		"publication_reason", reason, "cache_reason", d.reason, "deferred", reason == "",
		"pressure_or_compaction_bypass", d.deferApply && (reason == "pressure" || reason == "compaction"),
		"context_tokens", tokens, "estimated_saved_tokens", savings, "cache_price_known", c.Price.Known,
		"cache_price_ratio", c.Price.Ratio, "cache_price_source", c.Price.Source,
		"cache_hit_known", c.HitKnown, "cache_hit_rate", c.HitRate, "warm_hit_rate", c.WarmHitRate,
		"idle_cold_misses", c.IdleMisses, "idle_short_hits", c.IdleShortHits, "idle_long_hits", c.IdleLongHits,
		"rebuild_measured", c.RebuildKnown, "rebuild_share", c.RebuildShare, "rebuild_cost", d.rebuild,
		"forecast_savings", d.savings, "payback_future_requests", d.payback,
		"payback_unbounded", d.paybackUnbounded,
		"continuation_review", review,
		"forecast_future_requests", c.FutureRequests, "continuation_samples", c.ContinuationSamples)
}
