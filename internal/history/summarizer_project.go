package history

import (
	"bytes"
	"context"
	"log"
	"slices"
	"time"

	"foldport/internal/archive"
	"foldport/internal/promptstats"
)

func (s *Summarizer) Project(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, p Policy) (projected []byte, started bool, err error) {
	owner := summaryOwner{store, session}
	tokenTrigger := p.TokenTrigger && p.window > 0
	if !tokenTrigger && len(body) < p.TriggerBytes && s.ready(owner, false) == nil {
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
	available := selectUnfolded(units, views)

	if ready := s.ready(owner, true); ready != nil {
		for _, part := range ready.parts {
			first, past := pendingRange(available, part)
			if past <= first {
				continue
			}
			view, err := publishSummary(ctx, store, session, ttl, available[first:past], part)
			if err != nil {
				log.Printf("history summarizer %s: summary publication failed: %v", s.cfg.Model, err)
				continue
			}
			position, _ := slices.BinarySearchFunc(views, view.First, func(v archive.FoldView, first int) int { return v.First - first })
			views = slices.Insert(views, position, view)
			available = slices.Delete(available, first, past)
		}
	}
	projected = replaceHistoryViews(ctx, body, items, views)
	if tokenTrigger {
		target := s.cfg.AutoTargetTokens
		if target == 0 {
			target = p.window / 2
		}
		target = max(8192, target)
		overage := textTokens(projected) - target
		if target < p.window && overage >= minAutoSavings {
			inputs, savings := summaryInputs(body, items, available, p.BlockBytes, s.cfg.MaxInputBytes, s.cfg.MaxOutputTokens, overage)
			if savings >= minAutoSavings {
				started = s.start(owner, inputs, p)
			}
		}
	} else if len(projected) >= p.TriggerBytes {
		if span := nextSummaryRange(available, items, p.BlockBytes, s.cfg.MaxInputBytes); len(span) != 0 {
			started = s.start(owner, []summaryInput{summarySource(body, items, span)}, p)
		}
	}
	return projected, started, nil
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

func publishSummary(ctx context.Context, store *archive.Store, session string, ttl time.Duration, units []archive.FoldOffer, job summaryPart) (archive.FoldView, error) {
	v := archive.FoldView{First: units[0].First, Past: units[len(units)-1].Past, Summary: job.summary}
	// Stage only the exact span this result will replace. SyncFoldOffers may
	// reuse its input slice for the outstanding offers it returns.
	if _, _, err := store.SyncFoldOffers(ctx, session, ttl, slices.Clone(units), true, 0); err != nil {
		return v, err
	}
	refs, err := store.CommitHistoryFolds(ctx, session, ttl, []archive.FoldSubmission{{
		StartRef: job.start, EndRef: job.end, Summary: job.summary,
		MessageBytes: len(authoredMessage(exampleRef, "", job.summary)),
	}})
	if err != nil {
		return v, err
	}
	v.Ref = refs[0]
	return v, nil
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
