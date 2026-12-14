package history

import (
	"context"
	"log/slog"
	"time"

	"foldport/internal/archive"
	"foldport/internal/native"
	"foldport/internal/textunit"
)

// Manual and assisted turns share one placement scan. Only a notice proven on
// this exact prefix can count as an unanswered request to the primary model.
func (t *modelTurn) offer(ctx context.Context, p Policy, offered *bool, s *Summarizer) ([]byte, bool, error) {
	store, session, ttl := t.owner.store, t.owner.session, t.ttl
	body, items, views := t.body, t.items, t.views
	var replay offerNoticeReplay
	var err error
	if p.ReplayOfferNotices {
		replay, err = loadOfferNotices(ctx, store, session, ttl, body, items, views, p)
		if err != nil {
			return nil, false, err
		}
		replay.trackRanges = s != nil
		if replay.historyChanged {
			p.nudges.Reset(store, session)
		}
	}
	proof := grantProof(ctx, session, body, items, t.eligibility)
	tool, structured := compressionTool(body)
	started := false
	if tool != "" && !(p.QuietReceipts && quietResultBatch(items)) {
		available, pending := nudgeCandidates(body, items, t.available, p.QuietReceipts)
		tokens := p.tokensForView(body, items, views)
		if s != nil && structured && len(replay.unanswered) > 0 {
			prior := *t
			prior.available = replay.remaining(t)
			started = s.schedule(ctx, &prior, p, tokens, summaryReady{})
		}
		if !started && !(structured && replay.full) && p.nudges.offer(t.owner, p.window, tokens, pending, p.EarlyOffers) {
			_, offers, err := syncAuthoredOffers(ctx, store, session, ttl, available, true, 0, structured, proof, p)
			if err != nil {
				return nil, false, err
			}
			out, err := renderAuthored(ctx, body, items, views, offers, tool, p, structured, offered, replay)
			return out, false, err
		}
	}
	if err := store.CheckFoldOfferBranch(ctx, session, proof); err != nil {
		return nil, false, err
	}
	// Legacy projection staging is independent of grants already sent to the model.
	if _, _, err := store.SyncFoldOffers(ctx, session, ttl, nil, false, 0); err != nil {
		return nil, false, err
	}
	out, err := renderAuthored(ctx, body, items, views, nil, "", p, false, offered, replay)
	return out, started, err
}

func applySubmittedFolds(ctx context.Context, store *archive.Store, session string, body []byte, items []item, views []archive.FoldView, p Policy, now time.Time) ([]archive.FoldView, error) {
	if !p.BatchApplySubmitted {
		for _, view := range views {
			if !view.SubmittedAt.IsZero() {
				applied, err := store.ApplySubmittedFolds(ctx, session, views)
				if err != nil {
					return nil, err
				}
				native.Applied(ctx, applied, "immediate")
				break
			}
		}
		return views, nil
	}
	var oldest time.Time
	count := 0
	savings := 0
	for _, view := range views {
		if !view.SubmittedAt.IsZero() {
			count++
			if oldest.IsZero() || view.SubmittedAt.Before(oldest) {
				oldest = view.SubmittedAt
			}
			original := body[items[view.First].start:items[view.Past-1].end]
			replacement := authoredMessage(view.Ref, view.Topic, view.Summary)
			savings += max(0, (tokenWeight(original)-tokenWeight(replacement))/4)
		}
	}
	if count == 0 {
		return views, nil
	}
	applied := make([]archive.FoldView, 0, len(views)-count)
	for _, view := range views {
		if view.SubmittedAt.IsZero() {
			applied = append(applied, view)
		}
	}
	tokens := p.tokensForView(body, items, applied)
	reason := p.foldBatchReason(now.Sub(oldest), tokens, savings, items)
	if reason == "" {
		return applied, nil
	}
	committed, err := store.ApplySubmittedFolds(ctx, session, views)
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "foldport submitted summary batch applied", "session", session, "request_id", p.offerTrace.RequestID,
		"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "reason", reason, "folds", count)
	native.Applied(ctx, committed, reason)
	return views, nil
}

func nudgeCandidates(body []byte, items []item, units []archive.FoldOffer, quiet bool) ([]archive.FoldOffer, int) {
	var available []archive.FoldOffer
	pending := 0
	for lo := 0; lo < len(units); {
		if quiet && units[lo].Weight == 0 {
			lo++
			continue
		}
		hi := lo + 1
		for hi < len(units) && units[hi-1].Past == units[hi].First && (!quiet || units[hi].Weight > 0) {
			hi++
		}
		source := body[items[units[lo].First].start:items[units[hi-1].Past-1].end]
		if len(source) >= minRangeChars && textunit.Len(string(source)) >= minRangeChars {
			available = append(available, units[lo:hi]...)
			pending += (tokenWeight(source) + 3) / 4
		}
		lo = hi
	}
	return available, pending
}
