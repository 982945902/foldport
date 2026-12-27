package history

import (
	"bytes"
	"cmp"
	"context"
	"log"
	"log/slog"
	"slices"
	"time"

	"foldport/internal/archive"
	"foldport/internal/native"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
)

// modelTurn is the single authenticated placement and scheduling view for a
// request. Never retain its wire slices beyond the foreground projection.
type modelTurn struct {
	owner            summaryOwner
	ttl              time.Duration
	body             []byte
	items            []item
	eligibility      Policy
	units, available []archive.FoldOffer
	views            []archive.FoldView
}

func (s *Summarizer) Project(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, p Policy) ([]byte, bool, error) {
	return projectModelTurn(ctx, store, session, ttl, body, p, s, nil)
}

func projectModelTurn(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, p Policy, s *Summarizer, offered *bool) (out []byte, started bool, err error) {
	owner := summaryOwner{store, session}
	manual := s == nil || s.cfg.FallbackAfterOffer
	tokenTrigger := p.TokenTrigger && p.window > 0
	now := time.Now()
	var ready summaryReady
	if s != nil {
		ready = s.ready(owner, now)
		if ready[0] != nil && (ready[0].memory != p.memoryRevision() || manual && ready[0].boundary != p.compactionBoundary) {
			// A worker may have finished after a branch switch or a correction.
			s.consume(owner, ready, now)
			ready = summaryReady{}
		}
	}
	if !tokenTrigger && len(body) < p.TriggerBytes && ready[0] == nil {
		stored, err := store.HasFoldHistory(ctx, session)
		if err != nil || !stored {
			return body, false, err
		}
	}
	start, end, err := inputRange(body)
	if err == nil && end == 0 && manual {
		_, _, err = store.SyncFoldOffers(ctx, session, ttl, nil, false, 0)
	}
	if err != nil || end == 0 {
		return body, false, err
	}
	items, err := readItems(ctx, body, start, end, 0, p.QuietReceipts)
	if err != nil {
		return body, false, err
	}
	if p.Memory != nil || p.Learning != nil {
		// Keep the live journal operations out of the summary model and
		// preserve each complete tool group until the host compacts it.
		for i, it := range items {
			if it.memoryCall {
				if p.MemoryItems == nil {
					p.MemoryItems = make(map[int]ompwire.NoteKinds)
				}
				p.MemoryItems[i] |= ompwire.Open
			}
		}
	}
	eligibility := p
	eligibility.BlockBytes = 1 // Apply the savings threshold to a selected range, not the placement scan.
	if manual {
		eligibility.KeepRecent = p.preserveRecentText(body, items)
	} else {
		// Standalone automatic profiles protect the entire current user turn.
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].user {
				eligibility.KeepRecent = max(p.KeepRecent, len(items)-i)
				break
			}
		}
	}
	placement := eligibility
	if p.snapshot != nil {
		// A shaken group can shrink below the offer threshold. Keep its
		// endpoints for replay, without lowering the new-offer threshold.
		placement.QuietReceipts = true
	}
	units, err := foldOffers(ctx, session, body, items, safeGroups(items, placement), p)
	if err != nil {
		return body, false, err
	}
	views, err := store.MatchHistoryFolds(ctx, session, units)
	if err != nil {
		return body, false, err
	}
	if p.snapshot != nil {
		var rewrite frameRewrite
		views = p.replaySnapshot(ctx, store, session, body, items, units, views, &rewrite)
		if rewrite.end > 0 {
			// Canonicalize only the forwarded body, never the grant or archive.
			defer func() {
				if err == nil && len(out) >= rewrite.end && bytes.Equal(out[:rewrite.end], body[:rewrite.end]) {
					buf := make([]byte, 0, len(out)-(rewrite.end-rewrite.start)+len(rewrite.marker))
					buf = append(buf, out[:rewrite.start]...)
					buf = append(buf, rewrite.marker...)
					out = append(buf, out[rewrite.end:]...)
				}
			}()
		}
	}
	committed := views
	visible := p.visibleFolds(committed)
	assisted := s != nil && s.cfg.FallbackAfterOffer && ttl == 0
	views, submittedSavings, err := applySubmittedFolds(ctx, store, session, body, items, visible, p, now, assisted)
	if err != nil {
		return body, false, err
	}
	t := modelTurn{owner: owner, ttl: ttl, body: body, items: items, eligibility: eligibility,
		units: units, available: p.selectUnfolded(units, committed, ready[0] != nil), views: views}

	var tokens int
	if ready[0] != nil && (s.cfg.BatchApply || p.cache.Active) {
		tokens = p.tokensForView(body, items, views)
	}
	pendingSavings := 0
	if ready[0] != nil {
		batch, remaining := matchReadySummaries(t.available, body, items, ready)
		t.available = remaining
		reason := s.applyReason(ready[0], now, p, items, tokens, batch.savedTokens+submittedSavings)
		if len(batch.folds) > 0 {
			reason = p.reviewCache(ctx, reason, tokens, batch.savedTokens+submittedSavings, items)
		}
		if assisted && reason == "" && batch.sharesSubmittedRewrite(views) {
			reason = "with_submitted"
		}
		if assisted && reason != "" && len(batch.folds) > 0 && len(views) < len(visible) {
			// A verified, disjoint worker batch is about to change the prefix.
			// Publish any queued manual pieces with it, without another wait.
			applied, err := store.ApplySubmittedFolds(ctx, session, visible)
			if err != nil {
				return body, false, err
			}
			native.Applied(ctx, applied, "with_worker")
			views, t.views = visible, visible
		} else if reason == "immediate" && s.cfg.FallbackAfterOffer && len(batch.folds) > 0 && ready[0].partial {
			out, held, err := t.holdForAssistedFollowup(ctx, p, ready[0], now, batch.savedTokens, offered)
			if err != nil || held {
				return out, false, err
			}
		}
		if len(batch.folds) > 0 {
			p.logCacheDecision(ctx, session, "worker", reason, tokens, batch.savedTokens+submittedSavings)
		}
		if len(batch.folds) == 0 || reason != "" {
			if len(batch.folds) != 0 {
				if err := batch.publish(ctx, &t); err != nil {
					log.Printf("history summarizer %s: summary batch publication failed: %v", s.cfg.Model, err)
					return replaceHistoryViews(ctx, body, items, views, nil), false, ctx.Err()
				}
				t.views = append(t.views, batch.folds...)
				native.Applied(ctx, len(batch.folds), reason)
				slices.SortFunc(t.views, func(a, b archive.FoldView) int { return cmp.Compare(a.First, b.First) })
				slog.InfoContext(ctx, "foldport history summary batch committed", "session", session, "request_id", p.offerTrace.RequestID,
					"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "reason", reason, "folds", len(batch.folds), "estimated_saved_tokens", batch.savedTokens)
			}
			s.consume(owner, ready, now)
			ready = summaryReady{}
		} else {
			pendingSavings = batch.savedTokens
		}
	}
	if err := t.layerSummaries(ctx, &p); err != nil {
		return nil, false, err
	}
	if manual {
		return t.offer(ctx, p, offered, s)
	}
	projected := replaceHistoryViews(ctx, body, items, t.views, p.layer)
	if ready[1] != nil || ready[0] != nil && !s.cfg.BatchApply {
		return projected, false, nil
	}
	if tokenTrigger {
		started = s.schedule(ctx, &t, p, textTokens(projected)-p.toolSavings(t.views)-pendingSavings, ready)
	} else if len(projected) >= p.TriggerBytes {
		if span := nextSummaryRange(t.available, items, p.BlockBytes, s.cfg.MaxInputBytes); len(span) != 0 {
			started = s.start(ctx, owner, []summaryInput{p.summarySource(body, items, span)}, p, ready)
		}
	}
	return projected, started, nil
}

func (t *modelTurn) layerSummaries(ctx context.Context, p *Policy) error {
	if !p.TokenTrigger || p.window <= 0 || t.ttl != 0 || p.SummaryBudgetTokens <= 0 || len(t.views) == 0 {
		return nil
	}
	var err error
	p.layer, err = LayerSummaries(ctx, t.owner.store, t.owner.session, t.views, p.SummaryBudgetTokens, t.body, p.Memory)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A missing retrieval path cannot justify dropping an existing summary.
		slog.WarnContext(ctx, "foldport summary indexing failed", "request_id", p.offerTrace.RequestID, "error", err)
	}
	return nil
}

func (s *Summarizer) schedule(ctx context.Context, t *modelTurn, p Policy, tokens int, ready summaryReady) bool {
	target := s.cfg.AutoTargetTokens
	if target == 0 {
		target = p.window / 2
		if s.cfg.FallbackAfterOffer {
			// Keep long-window models from accumulating hundreds of thousands
			// of tokens while a primary model repeatedly ignores its offers.
			target = min(p.window/4, 128000)
		}
	}
	target = max(8192, target)
	overage := tokens - target
	if target >= p.window || overage < minAutoSavings || len(t.available) == 0 {
		return false
	}
	inputs, savings := summaryInputs(t.body, t.items, t.available, p, s.cfg, overage)
	return savings >= minAutoSavings && s.start(ctx, t.owner, inputs, p, ready)
}

func (s *Summarizer) applyReason(oldest *summaryBatch, now time.Time, p Policy, items []item, tokens, savings int) string {
	if oldest.boundary != p.compactionBoundary || p.cache.Compacted {
		return "compaction"
	}
	if !s.cfg.BatchApply {
		if p.window > 0 && tokens >= p.window*summaryPressure/100 && p.cache.Active {
			return "pressure"
		}
		if p.window > 0 && p.cache.decision(tokens, savings).deferApply {
			return ""
		}
		return "immediate"
	}
	return p.foldBatchReason(now.Sub(oldest.readyAt), tokens, savings, items)
}

func (p Policy) foldBatchReason(age time.Duration, tokens, savings int, items []item) string {
	if p.window > 0 && tokens >= p.window*summaryPressure/100 {
		return "pressure"
	}
	if p.cache.Compacted {
		return "compaction"
	}
	d := p.cache.decision(tokens, savings)
	if d.deferApply {
		return ""
	}
	if d.reason == "idle_cold" {
		return d.reason
	}
	if age >= summaryMaxDelay && savings > 0 {
		return "max_delay"
	}
	if p.ompAgentTurn || age < summaryBatchAge || !newUserTurn(items) {
		return ""
	}
	// Byte-triggered profiles have no pressure signal. Let staged work proceed
	// at a real user boundary after the minimum age.
	if p.window <= 0 {
		return "window_unknown"
	}
	if savings >= max(minAutoSavings, tokens/summarySavingsDivisor) {
		return "turn_boundary"
	}
	return ""
}

func newUserTurn(items []item) bool {
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].kind != "instruction" {
			return items[i].user
		}
	}
	return false
}

func pendingRange(units []archive.FoldOffer, job summaryPart) (int, int) {
	for i, unit := range units {
		if unit.StartRef != job.start {
			continue
		}
		for j := i; j < len(units); j++ {
			if j > i && units[j-1].Past != units[j].First {
				break
			}
			if units[j].EndRef == job.end {
				return i, j + 1
			}
		}
		break
	}
	return 0, 0
}

type summaryProjection struct {
	generated   []archive.GeneratedFold
	folds       []archive.FoldView
	candidates  map[int][]ompwire.Candidate // by batch position until commit assigns the archive ref
	savedTokens int
}

func (p summaryProjection) sharesSubmittedRewrite(views []archive.FoldView) bool {
	if len(p.folds) == 0 {
		return false
	}
	earliest := slices.MinFunc(p.folds, func(a, b archive.FoldView) int { return cmp.Compare(a.First, b.First) })
	// A submitted fold applied during this request already invalidates the
	// cache after its position. An earlier worker fold can extend that loss.
	return slices.ContainsFunc(views, func(view archive.FoldView) bool {
		return !view.SubmittedAt.IsZero() && view.First < earliest.First
	})
}

func matchReadySummaries(available []archive.FoldOffer, body []byte, items []item, ready summaryReady) (summaryProjection, []archive.FoldOffer) {
	var projection summaryProjection
	for _, batch := range ready {
		if batch == nil {
			break
		}
		for _, part := range batch.parts {
			first, past := pendingRange(available, part)
			if past <= first {
				continue
			}
			span := available[first:past]
			view := archive.FoldView{First: span[0].First, Past: span[len(span)-1].Past, Summary: part.summary}
			message := authoredMessage(exampleRef, "", part.summary)
			source := body[items[view.First].start:items[view.Past-1].end]
			projection.savedTokens += (tokenWeight(source) - tokenWeight(message)) / 4
			projection.generated = append(projection.generated, archive.GeneratedFold{
				FoldSubmission: archive.FoldSubmission{StartRef: part.start, EndRef: part.end, Summary: part.summary, MessageBytes: len(message)},
				First:          view.First, Past: view.Past, Source: source,
			})
			if len(part.candidates) > 0 {
				if projection.candidates == nil {
					projection.candidates = make(map[int][]ompwire.Candidate)
				}
				projection.candidates[len(projection.folds)] = part.candidates
			}
			projection.folds = append(projection.folds, view)
			available = slices.Delete(available, first, past)
		}
	}
	return projection, available
}

func (p summaryProjection) publish(ctx context.Context, t *modelTurn) error {
	refs, err := t.owner.store.CommitGeneratedFolds(ctx, t.owner.session, t.ttl, t.units, p.generated)
	if err != nil {
		return err
	}
	for i, ref := range refs {
		p.folds[i].Ref = ref
		if learning := t.eligibility.Learning; learning != nil {
			for _, candidate := range p.candidates[i] {
				if len(learning.Candidates) == ompwire.MaxCandidates {
					break
				}
				candidate.Ref = ref
				candidate.Item += p.folds[i].First
				learning.Candidates = append(learning.Candidates, candidate)
			}
		}
	}
	return nil
}

func (p Policy) summarySource(body []byte, items []item, units []archive.FoldOffer) summaryInput {
	first, last := units[0], units[len(units)-1]
	span := summaryInput{start: first.StartRef, end: last.EndRef, source: body[items[first.First].start:items[last.Past-1].end],
		settled: p.settled(first.First, last.Past)}
	if p.Learning != nil {
		span.learn = slices.ContainsFunc(items[first.First:last.Past], func(it item) bool { return it.kind == "assistant" })
	}
	return span
}

// Prioritize cited, settled evidence that pays for a batch on its own. Rank
// by conservative net reclaim within a tier. Never split a tool pair.
func summaryInputs(body []byte, items []item, units []archive.FoldOffer, p Policy, cfg SummarizerConfig, wanted int) ([]summaryInput, int) {
	type candidate struct {
		input summaryInput
		gain  int
	}
	var best [autoFoldBatchSize]candidate
	eligible := func(u archive.FoldOffer) bool {
		if p.QuietReceipts && u.Weight == 0 {
			return false
		}
		for _, it := range items[u.First:u.Past] {
			if it.summaryCall {
				return false
			}
		}
		return true
	}
	for lo := 0; lo < len(units); {
		if !eligible(units[lo]) || len(units[lo].Body) > cfg.MaxInputBytes {
			lo++
			continue
		}
		first := items[units[lo].First].start
		hi := lo + 1
		for hi < len(units) && units[hi-1].Past == units[hi].First && items[units[hi].Past-1].end-first <= cfg.MaxInputBytes && eligible(units[hi]) {
			hi++
		}
		// If the next span would be stranded below the minimum, move a
		// whole suffix across the cut only when both spans remain useful.
		if hi-lo > 1 && hi < len(units) && units[hi-1].Past == units[hi].First && eligible(units[hi]) && len(units[hi].Body) < p.BlockBytes {
			for split := hi - 1; split > lo; split-- {
				left := items[units[split-1].Past-1].end - first
				right := items[units[hi].Past-1].end - items[units[split].First].start
				if left < p.BlockBytes || right > cfg.MaxInputBytes {
					break
				}
				if right >= p.BlockBytes && min(left, right) > 4*cfg.MaxOutputTokens+summaryEnvelopeBytes {
					hi = split
					break
				}
			}
		}
		input := p.summarySource(body, items, units[lo:hi])
		lo = hi
		if len(input.source) < p.BlockBytes {
			continue
		}
		gain := (tokenWeight(input.source)-summaryEnvelopeBytes)/4 - cfg.MaxOutputTokens
		priority := input.settled && gain >= minAutoSavings
		for i, c := range best {
			otherPriority := c.input.settled && c.gain >= minAutoSavings
			if priority && !otherPriority || priority == otherPriority && gain > c.gain {
				copy(best[i+1:], best[i:])
				best[i] = candidate{input, gain}
				break
			}
		}
	}
	var inputs []summaryInput
	savings := 0
	for _, c := range best {
		if c.gain == 0 || savings >= wanted {
			break
		}
		inputs = append(inputs, c.input)
		savings += c.gain
	}
	return inputs, savings
}

func nextSummaryRange(units []archive.FoldOffer, items []item, minimum, maximum int) []archive.FoldOffer {
	first := 0
	for i, u := range units {
		if len(u.Body) > maximum {
			first = i + 1 // A call and its result must stay together.
			continue
		}
		end := items[u.Past-1].end
		if i > first && (units[i-1].Past != u.First || end-items[units[first].First].start > maximum) {
			first = i
		}
		if end-items[units[first].First].start >= minimum {
			return units[first : i+1]
		}
	}
	return nil
}

func replaceHistoryViews(ctx context.Context, body []byte, items []item, views []archive.FoldView, layer summaryLayer) []byte {
	if len(views) == 0 {
		return body
	}
	var out bytes.Buffer
	trace := promptstats.From(ctx)
	last := 0
	for _, v := range views {
		lo, hi := items[v.First].start, items[v.Past-1].end
		out.Write(body[last:lo])
		msg := layer.Message(v)
		out.Write(msg)
		measureHistory(trace, body, items[v.First:v.Past], msg)
		last = hi
	}
	out.Write(body[last:])
	return out.Bytes()
}
