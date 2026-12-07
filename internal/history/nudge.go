package history

import (
	"context"
	"log/slog"
	"time"

	"foldport/internal/archive"
	"foldport/internal/textunit"
)

// Below context pressure, reclaim at least this fraction of the live prompt
// before replacing its cached prefix at a user boundary.
const submittedBatchSavingsDivisor = 10

func projectTokenNudge(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, p Policy, offered *bool) ([]byte, error) {
	start, end, err := inputRange(body)
	if err != nil {
		return nil, err
	}
	if end == 0 {
		_, _, err := store.SyncFoldOffers(ctx, session, ttl, nil, false, 0)
		return body, err
	}
	items, err := readItems(ctx, body, start, end, 0, p.QuietReceipts)
	if err != nil {
		return nil, err
	}
	eligibility := p
	eligibility.KeepRecent = preserveRecentText(body, items, p.KeepRecent)
	eligibility.BlockBytes = 1
	units, err := foldOffers(ctx, session, body, items, safeGroups(items, eligibility), p.QuietReceipts)
	if err != nil {
		return nil, err
	}
	views, err := store.MatchHistoryFolds(ctx, session, units)
	if err != nil {
		return nil, err
	}
	committed := views
	views, err = applySubmittedFolds(ctx, store, session, body, items, committed, p, time.Now())
	if err != nil {
		return nil, err
	}
	proof := grantProof(ctx, session, body, items, eligibility)
	tool, structured := compressionTool(body)
	if tool != "" && !(p.QuietReceipts && quietResultBatch(items)) {
		available, pending := nudgeCandidates(body, items, selectUnfolded(units, committed), p.QuietReceipts)
		if p.nudges.offer(summaryOwner{store, session}, p.window, tokensForView(body, items, committed), pending) {
			_, offers, err := syncAuthoredOffers(ctx, store, session, ttl, available, true, 0, structured, proof, p)
			if err != nil {
				return nil, err
			}
			return renderNudged(ctx, store, session, ttl, body, items, views, offers, tool, p, structured, offered)
		}
	}
	if err := store.CheckFoldOfferBranch(ctx, session, proof); err != nil {
		return nil, err
	}
	// Legacy projection staging is independent of grants already sent to the model.
	if _, _, err := store.SyncFoldOffers(ctx, session, ttl, nil, false, 0); err != nil {
		return nil, err
	}
	return renderNudged(ctx, store, session, ttl, body, items, views, nil, "", p, false, offered)
}

func applySubmittedFolds(ctx context.Context, store *archive.Store, session string, body []byte, items []item, views []archive.FoldView, p Policy, now time.Time) ([]archive.FoldView, error) {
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
	tokens := tokensForView(body, items, applied)
	reason := submittedFoldBatchReason(now.Sub(oldest), p.window, tokens, savings, items)
	if reason == "" {
		return applied, nil
	}
	if err := store.ApplySubmittedFolds(ctx, session, views); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "foldport submitted summary batch applied", "session", session, "request_id", p.offerTrace.RequestID,
		"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "reason", reason, "folds", count)
	return views, nil
}

func submittedFoldBatchReason(age time.Duration, window, tokens, savings int, items []item) string {
	if window > 0 && tokens >= window*summaryPressure/100 {
		return "pressure"
	}
	if age >= summaryBatchAge && savings >= max(minAutoSavings, tokens/submittedBatchSavingsDivisor) && newUserTurn(items) {
		return "turn_boundary"
	}
	return ""
}

func renderNudged(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, items []item, views []archive.FoldView, offers []archive.FoldOffer, tool string, p Policy, structured bool, offered *bool) ([]byte, error) {
	var replay offerNoticeReplay
	if p.ReplayOfferNotices && len(items) > 0 {
		var err error
		replay, err = loadOfferNotices(ctx, store, session, ttl, body, items, views, p, structured && len(offers) > 0)
		if err != nil {
			return nil, err
		}
	}
	return renderAuthored(ctx, body, items, views, offers, tool, p, structured, offered, replay)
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
