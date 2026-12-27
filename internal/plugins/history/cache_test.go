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
	price := folds.CachePrice{Ratio: .05, Source: "fixture", Known: true}
	now := time.Unix(1000, 0)
	before := cacheUsage{started: now.Add(-4 * time.Second), finished: now.Add(-3 * time.Second), input: 288445, cached: 287279}
	after := cacheUsage{started: now.Add(-2 * time.Second), finished: now.Add(-time.Second), input: 249112, cached: 45184, historySaved: 41988}
	if got := observation.economics(scope, now, price); got.HitKnown || got.RebuildKnown || got.RebuildShare != 1 || got.Price != price {
		t.Fatalf("cold start should expose the rebuild prior: %+v", got)
	}
	var ordinary cacheObservation
	prompt := inspectCachePrompt([]byte(`{"input":["same prefix"]}`))
	ordinary.observe(scope, before, prompt)
	miss := after
	miss.historySaved = before.historySaved
	miss.cached = 0
	ordinary.observe(scope, miss, prompt)
	if got := ordinary.economics(scope, now, price); got.RebuildKnown || !got.HitKnown || got.HitRate != 0 {
		t.Fatalf("an ordinary provider miss is cold evidence without a measured rewrite: %+v", got)
	}

	observation.observe(scope, before, cachePrompt{})
	if got := observation.economics(scope, now, price); got.RebuildKnown || !got.HitKnown || got.RebuildShare != 1 {
		t.Fatalf("a warm baseline still needs the rebuild prior: %+v", got)
	}
	observation.observe(scope, after, cachePrompt{})
	got := observation.economics(scope, now, price)
	if !got.RebuildKnown || math.Abs(got.RebuildShare-202762.0/247946) > 1e-9 || math.Abs(got.HitRate-287279.0/288445) > 1e-9 {
		t.Fatalf("unexpected measured cache economics: %+v", got)
	}
	observation.observe(scope, before, cachePrompt{})
	if newer := observation.economics(scope, now, price); newer != got {
		t.Fatalf("an older completion changed the cache economics: %+v", newer)
	}
	for _, other := range []cacheScope{{scope.model, scope.lineage, "next"}, {scope.model, "other", scope.boundary}, {"other", scope.lineage, scope.boundary}} {
		if data := observation.economics(other, now, price); data.HitKnown || data.RebuildKnown || data.ContinuationSamples != 0 || data.Compacted != (other.boundary != scope.boundary) {
			t.Fatalf("scope change inherited observations: %+v", data)
		}
	}
	missing := cacheUsage{started: now.Add(2 * time.Second), finished: now.Add(3 * time.Second)}
	observation.observe(scope, missing, cachePrompt{})
	if got := observation.economics(scope, missing.finished, price); got.HitKnown || got.Price != price {
		t.Fatalf("missing provider usage was treated as a measured miss: %+v", got)
	}
}

func TestCacheObservationForecastAndAge(t *testing.T) {
	var observation cacheObservation
	scope := cacheScope{model: "6.2-sol", lineage: "branch", boundary: "compact"}
	price := folds.CachePrice{Ratio: .05, Source: "fixture", Known: true}
	start := time.Unix(1000, 0)
	prompt := inspectCachePrompt([]byte(`{"input":["same prefix"]}`))
	observe := func(at time.Time, input, cached int64, saved int) {
		observation.observe(scope, cacheUsage{started: at, finished: at.Add(time.Second), input: input, cached: cached, historySaved: saved}, prompt)
	}
	observe(start, 182147, 181066, 0)
	observe(start.Add(10*time.Second), 129488, 0, 60035)
	for i := 2; i <= 17; i++ {
		observe(start.Add(time.Duration(i)*20*time.Second), 129488, 128407, 60035)
	}
	now := start.Add(341 * time.Second)
	warm := observation.economics(scope, now, price)
	if !warm.RebuildKnown || warm.RebuildShare != 1 || warm.FutureRequests != 16 || warm.ContinuationSamples != 16 {
		t.Fatalf("warm continuations should carry measured PAPER rebuild through five minutes: %+v", warm)
	}
	beforeFive := observation.economics(scope, now.Add(5*time.Minute-time.Millisecond), price)
	afterFive := observation.economics(scope, now.Add(5*time.Minute+time.Millisecond), price)
	if beforeFive != warm || afterFive != warm {
		t.Fatalf("time alone should preserve the warm baseline and rebuild evidence: before=%+v after=%+v", beforeFive, afterFive)
	}
	observe(now.Add(time.Hour), 129488, 0, 60035)
	miss := observation.economics(scope, now.Add(time.Hour+time.Second), price)
	if !miss.HitKnown || miss.HitRate != 0 || !miss.RebuildKnown || miss.FutureRequests >= warm.FutureRequests {
		t.Fatalf("long-gap measured miss should lower continuation forecast: %+v", miss)
	}
	for i := 1; i <= 112; i++ {
		observe(now.Add(time.Hour+time.Duration(i)*time.Second), 129488, 128407, 60035)
	}
	longRun := observation.economics(scope, now.Add(time.Hour+113*time.Second), price)
	if longRun.ContinuationSamples != 129 || longRun.FutureRequests != 64 || !longRun.RebuildKnown {
		t.Fatalf("long active runs should retain the independent rewrite measurement: %+v", longRun)
	}
}

func TestCacheObservationLearnsIdleSurvivalFromComparableRequests(t *testing.T) {
	warmPrompt := inspectCachePrompt([]byte(`{"model":"m","input":[{"text":"old"}],"tools":[]}`))
	extended := inspectCachePrompt([]byte(`{"model":"m","input":[{"text":"old"},{"text":"new"}],"tools":[]}`))
	rewritten := inspectCachePrompt([]byte(`{"model":"m","input":[{"text":"summary"}],"tools":[]}`))
	changedControls := inspectCachePrompt([]byte(`{"model":"m","input":[{"text":"old"}],"tools":[{}]}`))
	scope := cacheScope{model: "m", lineage: "branch", boundary: "compact"}
	for _, tc := range []struct {
		name       string
		change     string
		wantMisses int
	}{
		{"repeated comparable misses", "", 2},
		{"fold rewrite", "fold", 1},
		{"equal-saving prefix rewrite", "rewrite", 1},
		{"tool declaration change", "history tool", 1},
		{"transport session change", "transport", 0},
		{"prompt control change", "controls", 1},
		{"overlapping request", "overlap", 1},
		{"unmeasured response", "missing", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o cacheObservation
			now := time.Unix(1000, 0)
			begin := func(gap time.Duration, prompt cachePrompt) (cacheUsage, folds.CacheEconomics) {
				now = now.Add(gap)
				u := cacheUsage{started: now, finished: now.Add(time.Second), input: 1000, incoming: prompt.fingerprint()}
				cost := o.begin(scope, &u, prompt, folds.CachePrice{})
				return u, cost
			}
			observe := func(gap time.Duration, prompt cachePrompt, cached int64, change string) {
				u, _ := begin(gap, warmPrompt)
				u.cached = cached
				switch change {
				case "fold":
					u.historySaved = 75
				case "history tool":
					u.historyTool = true
				case "transport":
					u.transport[0] = 1
				case "overlap":
					_, _ = begin(0, warmPrompt)
				case "missing":
					u.input = 0
				}
				o.observe(scope, u, prompt)
			}
			observe(time.Second, warmPrompt, 900, "")
			observe(2*time.Second, warmPrompt, 900, "")
			observe(time.Minute, warmPrompt, 0, "")
			short, guess := begin(2*time.Second, warmPrompt)
			if guess.IdleCold || guess.IdleMisses != 0 || guess.HitKnown {
				t.Fatalf("a prior miss alone should leave a shorter gap unknown: %+v", guess)
			}
			short.cached = 900
			o.observe(scope, short, warmPrompt)
			sent := warmPrompt
			if tc.change == "rewrite" {
				sent = rewritten
			} else if tc.change == "controls" {
				sent = changedControls
			}
			observe(time.Minute, sent, 0, tc.change)
			observe(2*time.Second, warmPrompt, 900, "")
			for range 112 {
				observe(2*time.Second, warmPrompt, 900, "")
			}
			u, got := begin(time.Minute, extended)
			if got.IdleMisses != tc.wantMisses || got.IdleCold != (tc.wantMisses == 2) {
				t.Fatalf("unexpected idle evidence: %+v", got)
			}
			if !got.IdleCold {
				return
			}
			// A comparable survivor at the same gap contradicts the idle inference.
			u.cached = 900
			o.observe(scope, u, extended)
			_, got = begin(2*time.Minute, extended)
			if got.IdleCold || got.IdleLongHits != 1 {
				t.Fatalf("long-gap hit should block a cold inference: %+v", got)
			}
		})
	}
}
