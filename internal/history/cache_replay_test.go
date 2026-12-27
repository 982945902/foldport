package history

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheReviewer(t *testing.T) {
	for _, tc := range []struct{ choice, want string }{{"short", ""}, {"uncertain", "savings"}, {"failed", "savings"}} {
		t.Run(tc.choice, func(t *testing.T) {
			var calls atomic.Int32
			model := gapTestJudge(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				b, _ := io.ReadAll(r.Body)
				if strings.Contains(string(b), "private task") {
					t.Error("prompt leaked")
				}
				if tc.choice == "failed" {
					w.WriteHeader(503)
					return
				}
				io.WriteString(w, `{"answers":{"duration":{"type":"choice","choice":"`+tc.choice+`","confidence":0.99}}}`)
			})
			p := Policy{}.WithCacheEconomics(CacheEconomics{Active: true, Price: CachePrice{.05, "fixture", true}, HitKnown: true, HitRate: 1, WarmHitRate: 1, RebuildShare: 1, FutureRequests: 100, Reviewer: model})
			p.cache.ReviewRetryAt = new(atomic.Int64)
			for _, reason := range []string{"pressure", "compaction", ""} {
				if p.reviewCache(context.Background(), reason, 180000, 60000, nil) != reason {
					t.Fatal(reason)
				}
			}
			if calls.Load() != 0 {
				t.Fatal("unexpected bypass review")
			}
			for range 2 {
				copy := p
				if got := copy.reviewCache(context.Background(), "savings", 180000, 60000, []item{{excerpt: "private task"}}); got != tc.want {
					t.Fatal(got)
				}
			}
			if tc.choice == "failed" {
				next := p.WithCacheEconomics(p.cache)
				if next.reviewCache(context.Background(), "savings", 180000, 60000, nil) != "savings" || *next.cache.review != "backoff" {
					t.Fatal("failure must back off and preserve local decision")
				}
			}
			if calls.Load() != 1 {
				t.Fatal("must review once per request")
			}
		})
	}
}

// Replay measurements are hindsight scenarios, not forecasts available at publication.
func TestCacheReplayInputEconomics(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		before, cached, retainedHit, saved, next int
		atFive, atTen                            bool
	}{
		{"short session", 288445, 287279, 45184, 41988, 5, false, false},
		{"long continuation", 182147, 181066, 0, 60035, 112, true, true},
		{"price sensitive", 196104, 194611, 43904, 50222, 24, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hit := float64(tc.cached) / float64(tc.before)
			retained := tc.cached - tc.saved
			c := CacheEconomics{Active: true, HitKnown: true, HitRate: hit, WarmHitRate: hit,
				RebuildKnown: true, RebuildShare: float64(retained-tc.retainedHit) / float64(retained),
				FutureRequests: float64(tc.next), ContinuationSamples: 1}
			for _, price := range []struct {
				ratio   float64
				publish bool
			}{{0.05, tc.atFive}, {0.10, tc.atTen}} {
				c.Price = CachePrice{Ratio: price.ratio, Known: true, Source: "scenario"}
				p := Policy{window: 872000}.WithCacheEconomics(c)
				for _, age := range []time.Duration{0, time.Minute} {
					got := p.foregroundReason(age, tc.before, tc.saved, []item{{kind: "result"}})
					if (got != "") != price.publish {
						t.Fatalf("ratio %.2f, age %s, publish=%t, reason %q", price.ratio, age, price.publish, got)
					}
				}
				p.window = tc.before
				if got := p.foregroundReason(0, tc.before, tc.saved, nil); got != "pressure" {
					t.Fatalf("pressure bypass = %q", got)
				}
			}
		})
	}
}
