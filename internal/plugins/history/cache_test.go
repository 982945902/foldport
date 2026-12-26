package history

import (
	"math"
	"testing"
	"time"

	folds "foldport/internal/history"
)

func TestCacheObservationMeasuresRetainedCacheRebuild(t *testing.T) {
	var observation cacheObservation
	scope := cacheScope{model: "6.2-sol", lineage: "branch", boundary: "compact"}
	now := time.Now()
	before := cacheUsage{started: now.Add(-4 * time.Second), finished: now.Add(-3 * time.Second), input: 288445, cached: 287279}
	after := cacheUsage{started: now.Add(-2 * time.Second), finished: now.Add(-time.Second), input: 249112, cached: 45184, historySaved: 41988}
	var ordinary cacheObservation
	ordinary.observe(scope, before)
	miss := after
	miss.historySaved = before.historySaved
	ordinary.observe(scope, miss)
	if got := ordinary.economics(scope, now, 0.05); got != (folds.CacheEconomics{}) {
		t.Fatalf("an ordinary provider miss was treated as a rewrite: %+v", got)
	}

	observation.observe(scope, before)
	if got := observation.economics(scope, now, 0.05); got != (folds.CacheEconomics{}) {
		t.Fatalf("a warm baseline alone does not measure a rebuild: %+v", got)
	}
	observation.observe(scope, after)
	got := observation.economics(scope, now, cachedInputRatio(scope.model, nil))
	if math.Abs(got.RebuildShare-202762.0/247946) > 1e-9 || math.Abs(got.HitRate-287279.0/288445) > 1e-9 || got.CachedPrice != 0.05 {
		t.Fatalf("unexpected cache economics: %+v", got)
	}
	observation.observe(scope, before)
	if newer := observation.economics(scope, now, 0.05); newer != got {
		t.Fatalf("an older completion changed the cache economics: %+v", newer)
	}
	compacted := scope
	compacted.boundary = "next-compact"
	if got := observation.economics(compacted, now, 0.05); got != (folds.CacheEconomics{}) {
		t.Fatalf("a compaction inherited old cache data: %+v", got)
	}
	if got := observation.economics(scope, now.Add(cacheSampleLifetime), 0.05); got != (folds.CacheEconomics{}) {
		t.Fatalf("expired measurements still influence policy: %+v", got)
	}

	cold := cacheUsage{started: now, finished: now.Add(time.Second), input: 251000, historySaved: 41988}
	observation.observe(scope, cold)
	if got := observation.economics(scope, cold.finished, 0.05); got.HitRate != 0 {
		t.Fatalf("the explicit provider miss was ignored: %+v", got)
	}
	missing := cacheUsage{started: now.Add(2 * time.Second), finished: now.Add(3 * time.Second)}
	observation.observe(scope, missing)
	if got := observation.economics(scope, missing.finished, 0.05); got != (folds.CacheEconomics{}) {
		t.Fatalf("missing provider usage retained an old estimate: %+v", got)
	}
}
