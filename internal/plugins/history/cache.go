package history

import (
	"bytes"
	"crypto/sha256"
	"math/bits"
	"net/http"
	"sync"
	"time"

	folds "foldport/internal/history"
	"foldport/internal/ompwire"
)

const cacheHistorySize = 8

type cacheScope struct {
	model, lineage, boundary string
}

type cacheUsage struct {
	started, finished time.Time
	input, cached     int64
	historySaved      int
	request           uint64
	incoming, sent    cachePrefix
	transport         [sha256.Size]byte
	historyTool       bool
}

// Compare the exact old input against the start of the next input, ignoring
// only its closing array bracket. Keep fingerprints, never prompt content.
type cachePrefix struct {
	controls, digest [sha256.Size]byte
	length           int
}

type cachePrompt struct {
	controls [sha256.Size]byte
	input    []byte
}

func inspectCachePrompt(body []byte) cachePrompt {
	var p cachePrompt
	body = bytes.TrimSpace(body)
	var start, end, inputs int
	valid := ompwire.Children(body, '{', func(key string, at int, raw []byte) {
		if key != "input" {
			return
		}
		inputs++
		if len(raw) > 2 && raw[0] == '[' && raw[len(raw)-1] == ']' {
			start, end = at, at+len(raw)
			p.input = bytes.TrimSpace(raw[1 : len(raw)-1])
		}
	})
	if !valid || inputs != 1 || len(p.input) == 0 {
		return cachePrompt{}
	}
	h := sha256.New()
	_, _ = h.Write(body[:start])
	_, _ = h.Write(body[end:])
	h.Sum(p.controls[:0])
	return p
}

func (p cachePrompt) fingerprint() cachePrefix {
	return cachePrefix{p.controls, sha256.Sum256(p.input), len(p.input)}
}

func (p cachePrompt) extends(old cachePrefix) bool {
	if old.length == 0 || old.length > len(p.input) || p.controls != old.controls {
		return false
	}
	tail := bytes.TrimSpace(p.input[old.length:])
	return (len(tail) == 0 || tail[0] == ',') && sha256.Sum256(p.input[:old.length]) == old.digest
}

func cacheTransport(h http.Header) [sha256.Size]byte {
	digest := sha256.New()
	for _, key := range []string{"X-OpenCode-Session-Id", "X-Conversation-Id", "X-Session-Id", "Session-Id", "Session_Id"} {
		_, _ = digest.Write([]byte(key))
		for _, value := range h.Values(key) {
			part := sha256.Sum256([]byte(value))
			_, _ = digest.Write(part[:])
		}
	}
	var signature [sha256.Size]byte
	digest.Sum(signature[:0])
	return signature
}

type idleSample struct {
	gap time.Duration
	hit bool
}

// Keep a bounded history per gap magnitude so a burst of short tool calls
// cannot evict every observation of a long pause.
type idleHistory struct {
	samples    [cacheHistorySize]idleSample
	size, next int
}

func (u cacheUsage) measured() bool {
	return u.input > 0 && u.cached >= 0 && u.cached <= u.input
}

type cacheObservation struct {
	mu     sync.Mutex
	scope  cacheScope
	latest cacheUsage
	hit    float64

	request  uint64
	idle     map[int]*idleHistory
	warmRun  int
	runs     [cacheHistorySize]int
	runCount int
	runNext  int

	rebuilds     [cacheHistorySize]float64
	rebuildCount int
	rebuildNext  int
}

func (o *cacheObservation) begin(scope cacheScope, usage *cacheUsage, incoming cachePrompt, price folds.CachePrice) folds.CacheEconomics {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.request++
	usage.request = o.request
	c := o.economics(scope, usage.started, price)
	if o.scope != scope || o.latest.request+1 != usage.request || !o.latest.measured() ||
		usage.started.Before(o.latest.finished) || usage.transport != o.latest.transport || !incoming.extends(o.latest.incoming) {
		c.HitKnown = false
		return c
	}
	gap := usage.started.Sub(o.latest.finished)
	var shortestMiss time.Duration
	for _, history := range o.idle {
		for _, sample := range history.samples[:history.size] {
			if !sample.hit && sample.gap <= gap {
				if c.IdleMisses == 0 || sample.gap < shortestMiss {
					shortestMiss = sample.gap
				}
				c.IdleMisses++
			}
		}
	}
	for _, history := range o.idle {
		for _, sample := range history.samples[:history.size] {
			if sample.hit {
				if sample.gap < shortestMiss {
					c.IdleShortHits++
				} else {
					c.IdleLongHits++
				}
			}
		}
	}
	// Require repeated losses at or below this gap, survival at a shorter
	// gap, and no survivor that contradicts the earliest eligible loss.
	c.IdleCold = c.IdleMisses >= 2 && c.IdleShortHits > 0 && c.IdleLongHits == 0
	// A miss alone does not identify the state of the next prefix.
	if c.HitRate == 0 {
		c.HitKnown = false
	}
	return c
}

func (o *cacheObservation) economics(scope cacheScope, now time.Time, price folds.CachePrice) folds.CacheEconomics {
	c := folds.CacheEconomics{Active: true, Price: price, RebuildShare: 1}
	if o.scope != scope {
		c.Compacted = o.scope.model == scope.model && o.scope.lineage == scope.lineage && o.scope.boundary != scope.boundary
		return c
	}
	if !o.latest.measured() || now.Before(o.latest.finished) {
		return c
	}
	c.HitKnown = true
	c.HitRate, c.WarmHitRate = o.hit, o.hit
	warm := o.warmRun
	for _, run := range o.runs[:o.runCount] {
		warm += run
	}
	c.ContinuationSamples = warm + o.runCount
	// Average the completed warm runs and the measured portion of the
	// ongoing run. A rewrite does not end a run, but a measured cold miss does.
	c.FutureRequests = float64(warm) / float64(o.runCount+1)
	if o.rebuildCount > 0 {
		var rebuild float64
		for _, sample := range o.rebuilds[:o.rebuildCount] {
			rebuild += sample
		}
		c.RebuildKnown = true
		c.RebuildShare = rebuild / float64(o.rebuildCount)
	}
	return c
}

func (o *cacheObservation) observe(scope cacheScope, next cacheUsage, sent cachePrompt) {
	o.mu.Lock()
	defer o.mu.Unlock()
	prev := o.latest
	if !next.started.After(prev.started) || next.request != 0 && next.request != o.request {
		return
	}
	if o.scope != scope {
		o.scope = scope
		o.warmRun = 0
		o.idle = nil
		o.runCount, o.runNext = 0, 0
		o.rebuildCount, o.rebuildNext = 0, 0
		prev = cacheUsage{}
	}
	if next.transport != prev.transport {
		o.idle = nil
	}
	next.sent = sent.fingerprint()
	o.latest = next
	if !next.measured() {
		return
	}
	o.hit = float64(next.cached) / float64(next.input)
	if !prev.measured() || next.started.Before(prev.finished) || next.transport != prev.transport ||
		next.request != 0 && next.request != prev.request+1 {
		return
	}

	estimatedSaved := int64(next.historySaved - prev.historySaved)
	if estimatedSaved == 0 {
		comparable := next.historyTool == prev.historyTool && sent.extends(prev.sent)
		if !comparable {
			return
		}
		// A zero after a zero cannot show that a populated cache was lost.
		if next.request != 0 && (next.cached > 0 || float64(prev.cached)/float64(prev.input) >= .9) {
			gap := next.started.Sub(prev.finished)
			bucket := bits.Len64(uint64(gap / time.Second))
			if o.idle == nil {
				o.idle = make(map[int]*idleHistory)
			}
			h := o.idle[bucket]
			if h == nil {
				h = new(idleHistory)
				o.idle[bucket] = h
			}
			h.samples[h.next] = idleSample{gap, next.cached > 0}
			h.next = (h.next + 1) % len(h.samples)
			h.size = min(h.size+1, len(h.samples))
		}
		if next.cached > 0 {
			o.warmRun++
		} else {
			o.runs[o.runNext] = o.warmRun
			o.runNext = (o.runNext + 1) % len(o.runs)
			o.runCount = min(o.runCount+1, len(o.runs))
			o.warmRun = 0
		}
		return
	}
	providerSaved := prev.input - next.input
	if estimatedSaved <= 0 || providerSaved <= 0 || providerSaved*2 < estimatedSaved || providerSaved > estimatedSaved*2 {
		return
	}
	// Only surviving tokens that fell out of the cache count as rebuild.
	if retained := prev.cached - providerSaved; retained > 0 {
		o.rebuilds[o.rebuildNext] = float64(max(0, retained-next.cached)) / float64(retained)
		o.rebuildNext = (o.rebuildNext + 1) % len(o.rebuilds)
		o.rebuildCount = min(o.rebuildCount+1, len(o.rebuilds))
		// This request's hits refer to the old prefix. Use its warm
		// predecessor as the baseline for the prefix now being reused.
		o.hit = float64(prev.cached) / float64(prev.input)
	}
}
