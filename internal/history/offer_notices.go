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
	Folds    []string      `json:"folds,omitempty"`
	Notices  []offerNotice `json:"notices"`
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
		anchor: foldAnchors(ctx, session, body, items, base),
		log:    offerNoticeLog{Boundary: p.compactionBoundary},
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
	if saved.Boundary != replay.log.Boundary || !slices.Equal(saved.Folds, replay.log.Folds) {
		replay.historyChanged, err = store.DiscardOfferNotices(ctx, session, replay.profile, raw)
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
	return replay, nil
}

func (r *offerNoticeReplay) remember(ctx context.Context, past int, message []byte) (bool, error) {
	proof, err := r.anchor(past)
	if err != nil {
		return false, err
	}
	r.log.Notices = append(r.notices, offerNotice{After: past - r.base, Proof: proof, Message: message})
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
