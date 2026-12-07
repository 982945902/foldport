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
	"foldport/internal/promptstats"
)

func (s *Summarizer) Project(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, p Policy) (projected []byte, started bool, err error) {
	owner := summaryOwner{store, session}
	tokenTrigger := p.TokenTrigger && p.window > 0
	now := time.Now()
	ready := s.ready(owner, now)
	if !tokenTrigger && len(body) < p.TriggerBytes && ready[0] == nil {
		stored, err := store.HasFoldHistory(ctx, session)
		if err != nil || !stored {
			return body, false, err
		}
	}
	start, end, err := inputRange(body)
	if err != nil || end == 0 {
		return body, false, err
	}
	items, err := readItems(ctx, body, start, end, 0, false)
	if err != nil {
		return body, false, err
	}
	eligibility := p
	eligibility.BlockBytes = 1 // Apply the savings threshold to a selected range, not the placement scan.
	eligibility.QuietReceipts = false
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].user {
			eligibility.KeepRecent = max(p.KeepRecent, len(items)-i)
			break
		}
	}
	units, err := foldOffers(ctx, session, body, items, safeGroups(items, eligibility), false)
	if err != nil {
		return body, false, err
	}
	views, err := store.MatchHistoryFolds(ctx, session, units)
	if err != nil {
		return body, false, err
	}
	committed := views
	views, err = applySubmittedFolds(ctx, store, session, body, items, committed, p, now)
	if err != nil {
		return body, false, err
	}
	available := selectUnfolded(units, committed)

	var tokens int
	if s.cfg.BatchApply && ready[0] != nil {
		tokens = tokensForView(body, items, views)
	}
	pendingSavings := 0
	if ready[0] != nil {
		batch, remaining := matchReadySummaries(available, body, items, ready)
		available = remaining
		reason := s.applyReason(ready[0], now, p, items, tokens, batch.savedTokens)
		if len(batch.folds) == 0 || reason != "" {
			if len(batch.folds) != 0 {
				if err := batch.publish(ctx, store, session, ttl); err != nil {
					log.Printf("history summarizer %s: summary batch publication failed: %v", s.cfg.Model, err)
					return replaceHistoryViews(ctx, body, items, views), false, ctx.Err()
				}
				views = append(views, batch.folds...)
				slices.SortFunc(views, func(a, b archive.FoldView) int { return cmp.Compare(a.First, b.First) })
				slog.InfoContext(ctx, "foldport history summary batch committed", "session", session, "request_id", p.offerTrace.RequestID,
					"profile", p.offerTrace.Profile, "group", p.offerTrace.Group, "reason", reason, "folds", len(batch.folds), "estimated_saved_tokens", batch.savedTokens)
			}
			s.consume(owner, ready, now)
			ready = summaryReady{}
		} else {
			pendingSavings = batch.savedTokens
		}
	}
	projected = replaceHistoryViews(ctx, body, items, views)
	if ready[1] != nil {
		return projected, false, nil
	}
	if tokenTrigger {
		target := s.cfg.AutoTargetTokens
		if target == 0 {
			target = p.window / 2
		}
		target = max(8192, target)
		overage := textTokens(projected) - pendingSavings - target
		if target < p.window && overage >= minAutoSavings {
			inputs, savings := summaryInputs(body, items, available, p.BlockBytes, s.cfg.MaxInputBytes, s.cfg.MaxOutputTokens, overage)
			if savings >= minAutoSavings {
				started = s.start(owner, inputs, p, ready)
			}
		}
	} else if len(projected) >= p.TriggerBytes {
		if span := nextSummaryRange(available, items, p.BlockBytes, s.cfg.MaxInputBytes); len(span) != 0 {
			started = s.start(owner, []summaryInput{summarySource(body, items, span)}, p, ready)
		}
	}
	return projected, started, nil
}

func (s *Summarizer) applyReason(oldest *summaryBatch, now time.Time, p Policy, items []item, tokens, savings int) string {
	if !s.cfg.BatchApply {
		return "immediate"
	}
	if oldest.boundary != p.compactionBoundary {
		return "compaction"
	}
	return p.foldBatchReason(now.Sub(oldest.readyAt), tokens, savings, items)
}

func (p Policy) foldBatchReason(age time.Duration, tokens, savings int, items []item) string {
	if p.window > 0 && tokens >= p.window*summaryPressure/100 {
		return "pressure"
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
	staged      []archive.FoldOffer
	submissions []archive.FoldSubmission
	folds       []archive.FoldView
	savedTokens int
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
			projection.savedTokens += (tokenWeight(body[items[view.First].start:items[view.Past-1].end]) - tokenWeight(message)) / 4
			projection.staged = append(projection.staged, span...)
			projection.submissions = append(projection.submissions, archive.FoldSubmission{StartRef: part.start, EndRef: part.end, Summary: part.summary, MessageBytes: len(message)})
			projection.folds = append(projection.folds, view)
			available = slices.Delete(available, first, past)
		}
	}
	return projection, available
}

func (p summaryProjection) publish(ctx context.Context, store *archive.Store, session string, ttl time.Duration) error {
	// Stage every selected span, then commit the summaries in one transaction.
	if _, _, err := store.SyncFoldOffers(ctx, session, ttl, p.staged, true, 0); err != nil {
		return err
	}
	refs, err := store.CommitHistoryFolds(ctx, session, ttl, p.submissions)
	if err != nil {
		return err
	}
	for i, ref := range refs {
		p.folds[i].Ref = ref
	}
	return nil
}

func summarySource(body []byte, items []item, units []archive.FoldOffer) summaryInput {
	first, last := units[0], units[len(units)-1]
	return summaryInput{first.StartRef, last.EndRef, body[items[first.First].start:items[last.Past-1].end]}
}

func summaryInputs(body []byte, items []item, units []archive.FoldOffer, minimum, maximum, outputTokens, wanted int) ([]summaryInput, int) {
	var inputs []summaryInput
	savings := 0
	for lo := 0; lo < len(units) && len(inputs) < autoFoldBatchSize && savings < wanted; {
		first := items[units[lo].First].start
		hi := lo + 1
		for hi < len(units) && units[hi-1].Past == units[hi].First && items[units[hi].Past-1].end-first <= maximum {
			hi++
		}
		input := summarySource(body, items, units[lo:hi])
		if size := len(input.source); size >= minimum && size <= maximum {
			if gain := tokenWeight(input.source)/4 - outputTokens; gain > 0 {
				inputs = append(inputs, input)
				savings += gain
			}
		}
		lo = hi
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

func replaceHistoryViews(ctx context.Context, body []byte, items []item, views []archive.FoldView) []byte {
	if len(views) == 0 {
		return body
	}
	var out bytes.Buffer
	trace := promptstats.From(ctx)
	last := 0
	for _, v := range views {
		lo, hi := items[v.First].start, items[v.Past-1].end
		out.Write(body[last:lo])
		msg := authoredMessage(v.Ref, v.Topic, v.Summary)
		out.Write(msg)
		measureHistory(trace, body, items[v.First:v.Past], msg)
		last = hi
	}
	out.Write(body[last:])
	return out.Bytes()
}
