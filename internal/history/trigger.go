package history

import (
	"bytes"
	"sync"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/promptstats"
)

const (
	nudgeGrowth    = 50000
	nudgeCadence   = 22500
	nudgePressure  = 65 // leave a response and a background pass before batch publication pressure
	minRangeChars  = 5000
	minAutoSavings = 4096
)

// Nudges tracks manual reminder cadence for one profile generation. Offers
// themselves are still authenticated against the current archived wire view.
type Nudges struct {
	mu      sync.Mutex
	byOwner map[summaryOwner]nudgeState
}

type nudgeState struct {
	window, baseline, shown int
	pressureShown           bool
	earlyPressureShown      bool
	cadenceReset            bool
	last                    nudgeObservation
	issued                  bool
	lowYield                int
}

type nudgeObservation struct {
	tokens, raw, saved int
}

const lowYieldLimit = 2

func (state nudgeState) unproductive(current nudgeObservation) bool {
	return state.issued && current.saved-state.last.saved < minAutoSavings
}

func (state nudgeState) backoff(window, cadence int, current nudgeObservation) (held, bypass bool) {
	if state.window != window || state.lowYield < lowYieldLimit-1 || !state.unproductive(current) || current.raw-state.last.raw >= cadence {
		return false, false
	}
	watermark := window * summaryPressure / 100
	bypass = current.tokens >= watermark && state.last.tokens < watermark
	return !bypass, bypass
}

func (p Policy) WithWindow(window int, nudges *Nudges) Policy {
	p.window, p.nudges = window, nudges
	return p
}

func (n *Nudges) Reset(store *archive.Store, session string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.byOwner, summaryOwner{store, session})
}

func (n *Nudges) resetCadence(owner summaryOwner) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if state, ok := n.byOwner[owner]; ok {
		state.cadenceReset = true
		n.byOwner[owner] = state
	}
}

func (n *Nudges) recordOffer(owner summaryOwner, window int, current nudgeObservation) {
	n.mu.Lock()
	defer n.mu.Unlock()
	state := n.byOwner[owner]
	if state.window != window {
		state = nudgeState{window: window, baseline: current.tokens}
	}
	if state.unproductive(current) {
		state.lowYield = min(lowYieldLimit, state.lowYield+1)
	} else {
		state.lowYield = 0
	}
	state.last, state.issued = current, true
	n.save(owner, state)
}

func offerCadence(early bool) int {
	if early {
		return 10000
	}
	return nudgeCadence
}

func (n *Nudges) holdReissue(owner summaryOwner, window int, early bool, current nudgeObservation) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	held, _ := n.byOwner[owner].backoff(window, offerCadence(early), current)
	return held
}

func (n *Nudges) offer(owner summaryOwner, window, pending int, early bool, current nudgeObservation) bool {
	tokens := current.tokens
	n.mu.Lock()
	defer n.mu.Unlock()
	state := n.byOwner[owner]
	if state.window != window {
		state = nudgeState{window: window, cadenceReset: true}
	}
	fresh := state.cadenceReset
	if fresh {
		state.baseline, state.shown = tokens, 0
		state.pressureShown, state.earlyPressureShown = false, false
		state.cadenceReset = false
	} else {
		state.baseline = min(state.baseline, tokens)
		state.shown = min(state.shown, tokens)
	}
	growth, cadence := nudgeGrowth, offerCadence(early)
	if early {
		growth = 20000
	}
	pressure := tokens >= window*nudgePressure/100
	earlyZone := tokens >= window/2
	grown := tokens-max(state.baseline, state.shown) >= cadence
	// Keep the 65% safety reminder independent of earlier offers. A change
	// in retrieval quality alone must not reissue the same pressure notice.
	held, bypass := state.backoff(window, cadence, current)
	show := !held && (pending >= max(5000, (window+50)/100) && (bypass || pressure && (!state.pressureShown || grown) ||
		!pressure && early && earlyZone && (!state.earlyPressureShown || grown)) ||
		!pressure && pending >= growth && (grown || fresh || early && state.shown == 0))
	state.earlyPressureShown = earlyZone && (state.earlyPressureShown || show)
	state.pressureShown = pressure && (state.pressureShown || show)
	if show {
		state.shown = tokens
	}
	n.save(owner, state)
	return show
}

// The caller holds n.mu.
func (n *Nudges) save(owner summaryOwner, state nudgeState) {
	if n.byOwner == nil {
		n.byOwner = make(map[summaryOwner]nudgeState)
	}
	if _, ok := n.byOwner[owner]; !ok && len(n.byOwner) >= 4096 {
		for key := range n.byOwner {
			delete(n.byOwner, key)
			break
		}
	}
	n.byOwner[owner] = state
}

// Approximate the token cost of the text wire, including its framing, without
// letting base64 and signed reasoning bytes masquerade as text pressure.
func textTokens(body []byte) int {
	return promptstats.Tokens(promptstats.Weight(bytes.TrimSpace(body)))
}

func tokenWeight(body []byte) int {
	weight := len(body)
	for _, c := range body {
		if c >= utf8.RuneSelf {
			weight++
		}
	}
	return weight
}

func (p Policy) toolSavings(views []archive.FoldView) int {
	var total int
	for index, saved := range p.ToolSavings {
		if saved > 0 && !foldedItem(views, index) {
			total += saved
		}
	}
	return total
}

func (p Policy) tokensForView(body []byte, items []item, views []archive.FoldView) int {
	tokens := textTokens(body) - p.toolSavings(views)
	for _, v := range views {
		original := body[items[v.First].start:items[v.Past-1].end]
		replacement := p.layer.Message(v)
		tokens += (tokenWeight(replacement) - tokenWeight(original)) / 4
	}
	return tokens
}

// Measure compression yield independently of shortening already-visible summaries
// and projecting tool results. Those can change without any new compression.
func (p Policy) observeNudge(body []byte, items []item, views []archive.FoldView) nudgeObservation {
	observation := nudgeObservation{raw: textTokens(body)}
	observation.tokens = observation.raw - p.toolSavings(views)
	for _, view := range views {
		source := tokenWeight(body[items[view.First].start:items[view.Past-1].end])
		full := tokenWeight(authoredMessage(view.Ref, view.Topic, view.Summary))
		replacement := full
		if display, layered := p.layer[view.First]; layered {
			replacement = tokenWeight(display.wire)
		}
		observation.tokens += (replacement - source) / 4
		observation.saved += (source - full) / 4
	}
	return observation
}

// Preserve every original endpoint for replay, but omit new work which
// would compete with a tool projection or remove its surviving witness.
func (p Policy) selectUnfolded(units []archive.FoldOffer, views []archive.FoldView, mutable bool) []archive.FoldOffer {
	if len(views) == 0 && len(p.ToolSavings) == 0 && len(p.MemoryItems) == 0 && !mutable {
		return units
	}
	available := make([]archive.FoldOffer, 0, len(units))
	j := 0
nextUnit:
	for _, u := range units {
		for j < len(views) && views[j].Past <= u.First {
			j++
		}
		if j == len(views) || u.Past <= views[j].First {
			if p.protects(u.First, u.Past) {
				continue
			}
			if len(p.ToolSavings) != 0 {
				for i := u.First; i < u.Past; i++ {
					if _, reserved := p.ToolSavings[i]; reserved {
						continue nextUnit
					}
				}
			}
			available = append(available, u)
		}
	}
	return available
}

func (p Policy) preserveRecentText(body []byte, items []item) int {
	weight := 0
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.kind != "" {
			weight += max(0, tokenWeight(body[it.start:it.end])-4*p.ToolSavings[i])
		}
		if weight >= 5000*4 {
			return max(p.KeepRecent, len(items)-i)
		}
	}
	return len(items)
}
