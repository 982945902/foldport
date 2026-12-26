package history

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"foldport/internal/archive"
)

const offerNoticeBudget = 24 << 10

type offerNotice struct {
	After   int             `json:"after"` // offset in input items after leading instructions
	Proof   string          `json:"proof"`
	Message json.RawMessage `json:"message"`
	offset  int             // current request's byte offset
}

type offerNoticeLog struct {
	Boundary string        `json:"boundary,omitempty"`
	Memory   string        `json:"memory,omitempty"`
	Folds    []string      `json:"folds,omitempty"`
	Notices  []offerNotice `json:"notices"`
	// Relative to the verified input prefix, excluding leading instructions.
	Ranges [][2]int `json:"ranges,omitempty"`
}

type offerNoticeReplay struct {
	store            *archive.Store
	session, profile string
	ttl              time.Duration
	base             int
	anchor           archive.FoldOfferProof
	notices          []offerNotice
	log              offerNoticeLog
	full             bool
	historyChanged   bool
	foldsChanged     bool
	unanswered       [][2]int
}

// Offer notices are prompt history, separate from the grants that decide whether
// an ID may be submitted. Reuse them only on the same unmodified input prefix.
func loadOfferNotices(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, items []item, views []archive.FoldView, p Policy) (offerNoticeReplay, error) {
	base := leadingInstructions(items)
	if base == len(items) {
		return offerNoticeReplay{}, nil
	}
	replay := offerNoticeReplay{
		store: store, session: session, profile: p.offerTrace.Profile, ttl: ttl, base: base,
		anchor: foldAnchors(ctx, session, body, items, base, nil),
		log:    offerNoticeLog{Boundary: p.compactionBoundary, Memory: p.memoryRevision()},
	}
	for _, view := range views {
		replay.log.Folds = append(replay.log.Folds, view.Ref)
	}
	raw, err := store.LoadOfferNotices(ctx, session, replay.profile)
	if err != nil || len(raw) == 0 {
		return replay, err
	}
	var saved offerNoticeLog
	if err := json.Unmarshal(raw, &saved); err != nil {
		return replay, err
	}
	sameContext := saved.Boundary == replay.log.Boundary && saved.Memory == replay.log.Memory
	if !sameContext || !slices.Equal(saved.Folds, replay.log.Folds) {
		// A partial submission changes the projected history. Discard its
		// stale prompt, retaining only proof of the remaining work this turn.
		partial, samePrefix := false, false
		if sameContext && len(saved.Notices) != 0 {
			last := saved.Notices[len(saved.Notices)-1]
			if last.After > 0 && last.After <= len(items)-base {
				proof, err := foldAnchors(ctx, session, body, items, base, nil)(base + last.After)
				if err != nil {
					return replay, err
				}
				if proof == last.Proof {
					samePrefix = true
					partial = partialCoverage(saved.Ranges, base, views)
					if last.After < len(items)-base {
						replay.unanswered = saved.Ranges
					}
				}
			}
		}
		discarded, err := store.DiscardOfferNotices(ctx, session, replay.profile, raw)
		// Discard stale instructions without treating a partial response as
		// a fresh conversation. Growth and pressure still trigger normally.
		replay.historyChanged = discarded && !samePrefix
		replay.foldsChanged = discarded && samePrefix && !partial
		return replay, err
	}
	last := 0
	for _, notice := range saved.Notices {
		if notice.After <= 0 || notice.After < last || notice.After > len(items)-base {
			break
		}
		past := base + notice.After
		proof, err := replay.anchor(past)
		if err != nil {
			return replay, err
		}
		if proof != notice.Proof || foldedItem(views, past-1) {
			break
		}
		notice.offset = items[past-1].end
		replay.notices = append(replay.notices, notice)
		last = notice.After
	}
	// Retain the sent prefix even when an older gateway already exceeded the cap.
	replay.full = len(raw) >= offerNoticeBudget && len(replay.notices) == len(saved.Notices)
	if len(replay.notices) == len(saved.Notices) && last > 0 && last < len(items)-base {
		replay.unanswered = saved.Ranges
	}
	return replay, nil
}

func (r *offerNoticeReplay) remember(ctx context.Context, past int, message []byte, offers []archive.FoldOffer) (bool, error) {
	proof, err := r.anchor(past)
	if err != nil {
		return false, err
	}
	r.log.Notices = append(r.notices, offerNotice{After: past - r.base, Proof: proof, Message: message})
	r.log.Ranges = make([][2]int, len(offers))
	for i, o := range offers {
		r.log.Ranges[i] = [2]int{o.First - r.base, o.Past - r.base}
	}
	body, err := json.Marshal(r.log)
	if err != nil {
		return false, err
	}
	if len(body) > offerNoticeBudget {
		return false, nil
	}
	err = r.store.SaveOfferNotices(ctx, r.session, r.profile, body, r.ttl)
	return err == nil, err
}

// Advertised ranges and matched folds are ordered, non-overlapping intervals.
func partialCoverage(ranges [][2]int, base int, views []archive.FoldView) bool {
	covered, j := 0, 0
	for _, span := range ranges {
		lo, hi := base+span[0], base+span[1]
		for j < len(views) && views[j].Past <= lo {
			j++
		}
		if j < len(views) && views[j].First <= lo && views[j].Past >= hi {
			covered++
		}
	}
	return covered > 0 && covered < len(ranges)
}

// Let the primary model keep control when it already addressed at least
// half the advertised text. Never send newly eligible items to the worker.
func (r offerNoticeReplay) remaining(t *modelTurn) []archive.FoldOffer {
	var offered, remaining, j int
	var units []archive.FoldOffer
	for _, span := range r.unanswered {
		if span[0] < 0 || span[1] <= span[0] || span[1] > len(t.items)-r.base {
			return nil
		}
		lo, hi := r.base+span[0], r.base+span[1]
		offered += tokenWeight(t.body[t.items[lo].start:t.items[hi-1].end])
		for j < len(t.available) && t.available[j].First < hi {
			u := t.available[j]
			if u.First >= lo && u.Past <= hi {
				units = append(units, u)
				remaining += tokenWeight(u.Body)
			}
			j++
		}
	}
	if remaining*2 <= offered {
		return nil
	}
	return units
}
