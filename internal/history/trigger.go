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

func (n *Nudges) offer(owner summaryOwner, window, tokens, pending int, early bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	state := n.byOwner[owner]
	fresh := state.window != window
	if fresh {
		state = nudgeState{window: window, baseline: tokens}
	} else {
		state.baseline = min(state.baseline, tokens)
		state.shown = min(state.shown, tokens)
	}
	growth, cadence := nudgeGrowth, nudgeCadence
	if early {
		growth, cadence = 20000, 10000
	}
	pressure := tokens >= window*nudgePressure/100
	earlyZone := tokens >= window/2
	grown := tokens-max(state.baseline, state.shown) >= cadence
	// Keep the 65% safety reminder independent of earlier offers. A change
	// in retrieval quality alone must not reissue the same pressure notice.
	show := pending >= max(5000, (window+50)/100) && (pressure && (!state.pressureShown || grown) ||
		!pressure && early && earlyZone && (!state.earlyPressureShown || grown)) ||
		!pressure && pending >= growth && (grown || fresh || early && state.shown == 0)
	state.earlyPressureShown = earlyZone && (state.earlyPressureShown || show)
	state.pressureShown = pressure && (state.pressureShown || show)
	if show {
		state.shown = tokens
	}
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
	return show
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
