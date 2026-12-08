package history

import (
	"bytes"
	"sync"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
)

const (
	nudgeGrowth    = 50000
	nudgeCadence   = 22500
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

func (n *Nudges) offer(owner summaryOwner, window, tokens, pending int) bool {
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
	pressure := tokens >= window*75/100
	grown := tokens-max(state.baseline, state.shown) >= nudgeCadence
	show := pressure && pending >= max(5000, (window+50)/100) && (!state.pressureShown || grown) ||
		!pressure && pending >= nudgeGrowth && (grown || fresh)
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
	weight := tokenWeight(body)
	if !bytes.Contains(body, []byte(`"image_url"`)) && !bytes.Contains(body, []byte(`"file_data"`)) && !bytes.Contains(body, []byte(`"encrypted_content"`)) {
		return (weight + 3) / 4
	}
	var walk func(byte, []byte, int)
	walk = func(kind byte, raw []byte, depth int) {
		ompwire.Children(raw, kind, func(key string, _ int, value []byte) {
			switch key {
			case "image_url", "file_data", "encrypted_content":
				weight -= tokenWeight(value)
			default:
				if depth < 4 && (value[0] == '[' || value[0] == '{') {
					walk(value[0], value, depth+1)
				}
			}
		})
	}
	walk('{', body, 0)
	return (weight + 3) / 4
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

func tokensForView(body []byte, items []item, views []archive.FoldView) int {
	tokens := textTokens(body)
	for _, v := range views {
		original := body[items[v.First].start:items[v.Past-1].end]
		replacement := authoredMessage(v.Ref, v.Topic, v.Summary)
		tokens += (tokenWeight(replacement) - tokenWeight(original)) / 4
	}
	return tokens
}

// selectUnfolded leaves committed placements available for matching, and
// returns only uncommitted units here for scheduling another fold.
func selectUnfolded(units []archive.FoldOffer, views []archive.FoldView) []archive.FoldOffer {
	if len(views) == 0 {
		return units
	}
	available := make([]archive.FoldOffer, 0, len(units))
	j := 0
	for _, u := range units {
		for j < len(views) && views[j].Past <= u.First {
			j++
		}
		if j == len(views) || u.Past <= views[j].First {
			available = append(available, u)
		}
	}
	return available
}

func preserveRecentText(body []byte, items []item, keep int) int {
	weight := 0
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.kind != "" {
			weight += tokenWeight(body[it.start:it.end])
		}
		if weight >= 5000*4 {
			return max(keep, len(items)-i)
		}
	}
	return len(items)
}
