package eval

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	CauseSubmittedFoldApply   = "submitted_fold_apply"
	CauseOfferNoticeBudget    = "offer_notice_budget_flush"
	CauseCompaction           = "compaction"
	CauseProxyRestart         = "proxy_restart"
	CauseIdleTTL              = "idle_ttl"
	CauseProviderFailover     = "provider_failover"
	CauseUnknownPrefixMutate  = "unknown_prefix_mutation"
)

type logEvents struct {
	restarts          []time.Time
	offersIssued      map[string][]time.Time
	submittedApplied  map[string][]submittedApplyEvent
	toolTrimAttempts  int
	toolTrimFallbacks int
	summaryCalls      int
	summaryFailures   int
}

type submittedApplyEvent struct {
	at     time.Time
	reason string
	folds  int
}

type magpieReq struct {
	at           time.Time
	session      string
	model        string
	provider     string
	uncachedIn   int64
	cachedRead   int64
	output       int64
	upBytes      int64
	plainBytes   int64
	ws           bool
	isFullResend bool
}

func (r magpieReq) totalInput() int64 {
	return r.uncachedIn + r.cachedRead
}

func (r magpieReq) hitRate() float64 {
	tot := r.totalInput()
	if tot <= 0 {
		return 0
	}
	return float64(r.cachedRead) / float64(tot)
}

// attributeCacheBusts scans each main session chronologically and identifies
// significant cache drops, matching them against Foldport lifecycle events.
func attributeCacheBusts(bySession map[string][]magpieReq, logs *logEvents) []CacheBust {
	var busts []CacheBust
	for session, reqs := range bySession {
		if len(reqs) < 2 {
			continue
		}
		slices.SortFunc(reqs, func(a, b magpieReq) int {
			return a.at.Compare(b.at)
		})
		for i := 1; i < len(reqs); i++ {
			prev := reqs[i-1]
			cur := reqs[i]
			prevTot := prev.totalInput()
			curTot := cur.totalInput()
			if prevTot < 20_000 || curTot <= 0 {
				continue
			}

			// Detect a significant cache bust:
			// 1) Complete cache drop (cr == 0) on a warm session (>=20k tokens), OR
			// 2) Prefix collapse: prev had >=30k cached, current drops >=30% of prev cached AND pays >=25k uncached, OR
			// 3) Mid-prefix offer-notice flush pattern: FULL resend with -4k..-15k token drop & >=8k uncached recompute.
			delta := curTot - prevTot
			completeDrop := cur.cachedRead == 0 && cur.uncachedIn >= 20_000
			prefixCollapse := prev.cachedRead >= 30_000 &&
				float64(cur.cachedRead) < float64(prev.cachedRead)*0.70 &&
				cur.uncachedIn >= 25_000
			offerFlushDrop := cur.isFullResend &&
				delta <= -4_000 && delta >= -15_000 &&
				cur.uncachedIn >= 8_000 &&
				hasNearTimestamp(logs.offersIssuedFor(session), cur.at, 10*time.Second, 3*time.Second)

			if !completeDrop && !prefixCollapse && !offerFlushDrop {
				continue
			}

			// Estimate wasted uncached tokens: exclude natural positive growth between turns.
			growth := max(int64(0), delta)
			wasted := cur.uncachedIn - growth
			if wasted < 0 {
				wasted = 0
			}
			if wasted > cur.uncachedIn {
				wasted = cur.uncachedIn
			}

			cause, evidence := classifyBust(session, prev, cur, logs)
			busts = append(busts, CacheBust{
				At:               cur.at,
				Session:          session,
				Model:            cur.model,
				Provider:         cur.provider,
				Cause:            cause,
				Evidence:         evidence,
				PrevTotalTokens:  prevTot,
				TotalTokens:      curTot,
				DeltaTokens:      delta,
				PrevCachedTokens: prev.cachedRead,
				CachedTokens:     cur.cachedRead,
				UncachedTokens:   cur.uncachedIn,
				WastedTokens:     wasted,
				WastedUSD:        estimateUncachedDeltaUSD(cur.model, wasted),
				HitRate:          cur.hitRate(),
				FullResend:       cur.isFullResend,
			})
		}
	}
	slices.SortFunc(busts, func(a, b CacheBust) int {
		return b.At.Compare(a.At)
	})
	return busts
}

func classifyBust(session string, prev, cur magpieReq, logs *logEvents) (string, string) {
	prevTot := prev.totalInput()
	curTot := cur.totalInput()
	delta := curTot - prevTot
	gap := cur.at.Sub(prev.at)

	// 1. Auto-compaction / major context reset
	if delta <= -50_000 && float64(curTot) < float64(prevTot)*0.65 {
		return CauseCompaction, fmt.Sprintf("上下文大幅收缩 %d -> %d (%d tokens)", prevTot, curTot, delta)
	}

	// 2. Planned submitted summary batch application
	if ev, ok := findNearSubmittedApply(logs.submittedAppliedFor(session), cur.at, 15*time.Second, 5*time.Second); ok {
		return CauseSubmittedFoldApply, fmt.Sprintf("应用已提交摘要批次（reason=%s, folds=%d, Δ=%d tokens）", ev.reason, ev.folds, delta)
	}

	// 3. Offer notice 24KiB budget retirement flush
	if delta <= -4_000 && delta >= -15_000 && hasNearTimestamp(logs.offersIssuedFor(session), cur.at, 10*time.Second, 3*time.Second) {
		return CauseOfferNoticeBudget, fmt.Sprintf("offer 触发同窗内上下文净降 %d tokens（疑似 24KiB offerNoticeBudget 清零重放）", delta)
	}

	// 4. Foldport proxy restart
	if restartAt, ok := findNearRestart(logs.restartTimes(), cur.at, 120*time.Second, 5*time.Second); ok {
		return CauseProxyRestart, fmt.Sprintf("Foldport 于 %s 重启（距本请求 %s）", restartAt.Format("15:04:05"), cur.at.Sub(restartAt).Truncate(time.Second))
	}

	// 5. Upstream provider failover
	if prev.provider != "" && cur.provider != "" && prev.provider != cur.provider {
		return CauseProviderFailover, fmt.Sprintf("上游切换 %s -> %s", prev.provider, cur.provider)
	}

	// 6. Upstream cache TTL expiry after idle gap
	if cur.cachedRead == 0 && gap >= 5*time.Minute {
		return CauseIdleTTL, fmt.Sprintf("会话空闲 %s 后缓存过期（cache_read=0）", gap.Truncate(time.Second))
	}

	// 7. Unattributed prefix mutation or shard miss
	var parts []string
	if cur.isFullResend {
		parts = append(parts, "触发 FULL 重传")
	}
	parts = append(parts, fmt.Sprintf("Δ=%+d tokens, cr %d -> %d (间隔 %s)", delta, prev.cachedRead, cur.cachedRead, gap.Truncate(time.Second)))
	return CauseUnknownPrefixMutate, strings.Join(parts, "；")
}

func (l *logEvents) restartTimes() []time.Time {
	if l == nil {
		return nil
	}
	return l.restarts
}

func (l *logEvents) offersIssuedFor(session string) []time.Time {
	if l == nil || l.offersIssued == nil {
		return nil
	}
	return l.offersIssued[session]
}

func (l *logEvents) submittedAppliedFor(session string) []submittedApplyEvent {
	if l == nil || l.submittedApplied == nil {
		return nil
	}
	return l.submittedApplied[session]
}

func hasNearTimestamp(times []time.Time, target time.Time, before, after time.Duration) bool {
	for _, ts := range times {
		diff := target.Sub(ts)
		if diff >= -after && diff <= before {
			return true
		}
	}
	return false
}

func findNearRestart(times []time.Time, target time.Time, before, after time.Duration) (time.Time, bool) {
	var best time.Time
	found := false
	for _, ts := range times {
		diff := target.Sub(ts)
		if diff >= -after && diff <= before {
			if !found || ts.After(best) {
				best = ts
				found = true
			}
		}
	}
	return best, found
}

func findNearSubmittedApply(events []submittedApplyEvent, target time.Time, before, after time.Duration) (submittedApplyEvent, bool) {
	for _, ev := range events {
		diff := target.Sub(ev.at)
		if diff >= -after && diff <= before {
			return ev, true
		}
	}
	return submittedApplyEvent{}, false
}
