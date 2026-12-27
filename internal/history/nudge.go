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
		if replay.historyChanged {
			p.nudges.Reset(store, session)
		} else if replay.foldsChanged {
			p.nudges.resetCadence(t.owner)
		}
	}
	proof := grantProof(ctx, session, body, items, t.eligibility)
	tool, structured := compressionTool(body)
	started := false
	if tool != "" && !(p.QuietReceipts && quietResultBatch(items)) {
		available, pending := nudgeCandidates(body, items, t.available, p.QuietReceipts)
		observation := p.observeNudge(body, items, views)
		if s != nil && structured && len(replay.unanswered) > 0 {
			prior := *t
			prior.available = replay.remaining(t)
			started = s.schedule(ctx, &prior, p, observation.tokens, summaryReady{})
		}
		if !started && !(structured && replay.full) && p.nudges.offer(t.owner, p.window, pending, p.EarlyOffers, observation) {
			_, offers, err := syncAuthoredOffers(ctx, store, session, ttl, available, true, 0, structured, proof, p)
			if err != nil {
				return nil, false, err
			}
			sent := false
			out, err := renderAuthored(ctx, body, items, views, offers, tool, p, structured, &sent, replay)
			if err == nil && (sent || !structured && len(offers) != 0) {
				p.nudges.recordOffer(t.owner, p.window, observation)
			}
			if sent && offered != nil {
				*offered = true
			}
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

// A partially successful worker can share one projection with the primary
// model's next submission. Only wait when there is a substantially larger
// remainder to offer on the same live tool continuation.
func (t *modelTurn) holdForAssistedFollowup(ctx context.Context, p Policy, batch *summaryBatch, now time.Time, savings int, offered *bool) ([]byte, bool, error) {
	if t.ttl != 0 || p.window <= 0 || p.ompAgentTurn || !toolContinuation(t.items) ||
		now.Sub(batch.readyAt) >= summaryLifetime-assistedFollowupWait {
		return nil, false, nil
	}
	observation := p.observeNudge(t.body, t.items, t.views)
	tokens := observation.tokens
	// Reclaim an eighth of the live input immediately, even below pressure.
	if tokens >= p.window*summaryPressure/100 || savings >= max(minAutoSavings, tokens/8) {
		return nil, false, nil
	}
	tool, structured := compressionTool(t.body)
	if !structured || p.QuietReceipts && quietResultBatch(t.items) {
		return nil, false, nil
	}

	batch.followupMu.Lock()
	defer batch.followupMu.Unlock()
	if !batch.followupUntil.IsZero() && !now.Before(batch.followupUntil) {
		return nil, false, nil
	}
	store, session := t.owner.store, t.owner.session
	replay, err := loadOfferNotices(ctx, store, session, t.ttl, t.body, t.items, t.views, p)
	if p.nudges != nil {
		if replay.historyChanged {
			p.nudges.Reset(store, session)
		} else if replay.foldsChanged {
			p.nudges.resetCadence(t.owner)
		}
	}
	if err != nil || len(replay.notices) == 0 {
		return nil, false, err
	}
	last := replay.notices[len(replay.notices)-1]
	if !batch.followupUntil.IsZero() {
		if last.After != len(t.items)-replay.base || last.After != batch.followupAfter || last.Proof != batch.followupProof {
			return nil, false, nil
		}
		if err := t.layerSummaries(ctx, &p); err != nil {
			return nil, false, err
		}
		out, err := renderAuthored(ctx, t.body, t.items, t.views, nil, "", p, false, offered, replay)
		return out, true, err
	}
	if replay.full {
		return nil, false, nil
	}
	// Reoffer only ranges from the preceding authenticated notice and keep
	// the generated ranges out of this offer.
	remaining, pending := nudgeCandidates(t.body, t.items, replay.remaining(t), p.QuietReceipts)
	if pending < max(minAutoSavings, 2*savings) || p.nudges != nil && p.nudges.holdReissue(t.owner, p.window, p.EarlyOffers, observation) {
		return nil, false, nil
	}
	proof := grantProof(ctx, session, t.body, t.items, t.eligibility)
	_, offers, err := syncAuthoredOffers(ctx, store, session, t.ttl, remaining, true, 0, true, proof, p)
	if err != nil || len(offers) == 0 {
		return nil, false, err
	}
	if err := t.layerSummaries(ctx, &p); err != nil {
		return nil, false, err
	}
	past := len(t.items)
	anchor, err := replay.anchor(past)
	if err != nil {
		return nil, false, err
	}
	sent := false
	out, err := renderAuthored(ctx, t.body, t.items, t.views, offers, tool, p, true, &sent, replay)
	if err != nil || !sent {
		return nil, false, err
	}
	if offered != nil {
		*offered = true
	}
	if p.nudges != nil {
		p.nudges.recordOffer(t.owner, p.window, observation)
	}
	batch.followupUntil = time.Now().Add(assistedFollowupWait)
	batch.followupAfter = past - replay.base
	batch.followupProof = anchor
	slog.InfoContext(ctx, "foldport history summary awaiting primary follow-up", "session", session, "request_id", p.offerTrace.RequestID,
		"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "offers", len(offers), "estimated_saved_tokens", savings)
	return out, true, nil
}

func toolContinuation(items []item) bool {
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.user || it.kind == "assistant" || it.kind == "call" {
			return false
		}
		if it.kind == "result" {
			return true
		}
	}
	return false
}

// A real user turn or a worker publication can share the rewrite. A pending
// batch's age relaxes the batching threshold once the rewrite is economical.
func (p Policy) foregroundReason(age time.Duration, tokens, savings int, items []item) string {
	switch {
	case p.window <= 0 || tokens >= p.window*summaryPressure/100:
		return "pressure"
	case p.cache.Compacted:
		return "compaction"
	}
	d := p.cache.decision(tokens, savings)
	switch {
	case d.deferApply:
		return ""
	case d.reason == "idle_cold":
		return d.reason
	case age >= time.Minute:
		return "max_delay"
	case savings >= 32000 || savings*summarySavingsDivisor >= tokens:
		return "savings"
	case !p.ompAgentTurn && newUserTurn(items):
		return "turn_boundary"
	}
	return ""
}

func applySubmittedFolds(ctx context.Context, store *archive.Store, session string, body []byte, items []item, views []archive.FoldView, p Policy, now time.Time, assisted bool) ([]archive.FoldView, int, error) {
	if !p.BatchApplySubmitted && !assisted {
		for _, view := range views {
			if !view.SubmittedAt.IsZero() {
				applied, err := store.ApplySubmittedFolds(ctx, session, views)
				if err != nil {
					return nil, 0, err
				}
				native.Applied(ctx, applied, "immediate")
				break
			}
		}
		return views, 0, nil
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
		return views, 0, nil
	}
	applied := make([]archive.FoldView, 0, len(views)-count)
	for _, view := range views {
		if view.SubmittedAt.IsZero() {
			applied = append(applied, view)
		}
	}
	tokens := p.tokensForView(body, items, applied)
	var reason string
	if assisted {
		reason = p.foregroundReason(now.Sub(oldest), tokens, savings, items)
	} else {
		reason = p.foldBatchReason(now.Sub(oldest), tokens, savings, items)
	}
	reason = p.reviewCache(ctx, reason, tokens, savings, items)
	p.logCacheDecision(ctx, session, "submitted", reason, tokens, savings)
	if reason == "" {
		return applied, savings, nil
	}
	committed, err := store.ApplySubmittedFolds(ctx, session, views)
	if err != nil {
		return nil, 0, err
	}
	slog.InfoContext(ctx, "foldport submitted summary batch applied", "session", session, "request_id", p.offerTrace.RequestID,
		"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "reason", reason, "folds", count)
	native.Applied(ctx, committed, reason)
	return views, 0, nil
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
