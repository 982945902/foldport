package history

import (
	"strings"
	"sync"
	"time"

	folds "foldport/internal/history"
)

const cacheSampleLifetime = 5 * time.Minute

func cachedInputRatio(model string, override *float64) float64 {
	if override != nil {
		return *override
	}
	model = strings.ToLower(strings.TrimSpace(model))
	switch model[strings.LastIndexByte(model, '/')+1:] {
	case "gpt-6.3-astra", "6.3-astra", "auto-gpt-6-3-astra", "gpt-6.2-sol", "6.2-sol", "auto-gpt-6-2-sol":
		return 0.05
	default:
		return 0.1
	}
}

type cacheScope struct {
	model, lineage, boundary string
}

type cacheUsage struct {
	started, finished time.Time
	input, cached     int64
	historySaved      int
}

type cacheObservation struct {
	mu           sync.Mutex
	scope        cacheScope
	latest       cacheUsage
	hitRate      float64
	rebuildShare float64
	rebuildAt    time.Time
}

func (o *cacheObservation) economics(scope cacheScope, now time.Time, price float64) folds.CacheEconomics {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.scope != scope || now.Sub(o.latest.finished) > cacheSampleLifetime || now.Sub(o.rebuildAt) > cacheSampleLifetime {
		return folds.CacheEconomics{}
	}
	return folds.CacheEconomics{HitRate: o.hitRate, RebuildShare: o.rebuildShare, CachedPrice: price}
}

func (o *cacheObservation) observe(scope cacheScope, next cacheUsage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	prev := o.latest
	if !next.started.After(prev.started) {
		return
	}
	if o.scope != scope || next.started.Sub(prev.finished) > cacheSampleLifetime {
		o.scope = scope
		o.rebuildShare, o.rebuildAt = 0, time.Time{}
		prev = cacheUsage{}
	}
	o.latest = next
	o.hitRate = 0
	if next.input <= 0 || next.cached < 0 || next.cached > next.input {
		o.rebuildShare, o.rebuildAt = 0, time.Time{}
		return
	}
	o.hitRate = float64(next.cached) / float64(next.input)

	// Require consecutive, non-overlapping requests with a history rewrite
	// and corroborating provider input reduction. A cache drop on an ordinary
	// continuation is a real miss, but supplies no rewrite cost estimate.
	estimatedSaved := int64(next.historySaved - prev.historySaved)
	providerSaved := prev.input - next.input
	if prev.input <= 0 || prev.cached <= 0 || prev.cached > prev.input || next.started.Before(prev.finished) ||
		estimatedSaved <= 0 || providerSaved <= 0 || float64(providerSaved)/float64(estimatedSaved) < 0.5 || float64(providerSaved)/float64(estimatedSaved) > 2 {
		return
	}
	// Assume the removed input was cached. Only surviving tokens that fell
	// out of cache count toward the rebuild charge.
	retainedCache := prev.cached - providerSaved
	if retainedCache <= 0 {
		o.rebuildShare, o.rebuildAt = 0, time.Time{}
		return
	}
	o.rebuildShare = float64(max(0, retainedCache-next.cached)) / float64(retainedCache)
	o.rebuildAt = next.finished
	// The rewrite request's cache hit describes the cache before it rebuilt
	// the prefix. Estimate steady-state hits from its warm predecessor.
	if o.rebuildShare > 0 {
		o.hitRate = float64(prev.cached) / float64(prev.input)
	}
}
