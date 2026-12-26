package jev

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"foldport/internal/archive"
)

// RetrievalFeedback is derived from the supplied transcript, never from a
// process-wide counter. Replays cannot add successes or borrow a sibling's reads.
type RetrievalFeedback struct {
	Early     bool
	Reason    string
	Protected []int // at most two recent repeated reads on this branch
}

const (
	readBudget   = 8 << 10
	streakBudget = 16 << 10
)

type lookupResult struct {
	Hits      []struct{ Ref string } `json:"hits"`
	Page      *archive.Page          `json:"page"`
	Error     string                 `json:"error"`
	Truncated bool                   `json:"truncated"`
}

// One tool call is one observation, even if it returned eight pages.
func lookupReceipt(x *exchange, name string, search bool) []lookupResult {
	if x.typ != "function_call" || len(x.output.data) > 64<<10 || len(x.args) > 64<<10 {
		return nil
	}
	o, ok := x.original()
	if !ok {
		return nil
	}
	text, ok := plainText(o)
	if !ok {
		return nil
	}
	type requestItem struct {
		Ref    string `json:"ref"`
		Offset int    `json:"offset"`
	}
	var args struct {
		requestItem
		Items []requestItem `json:"items"`
	}
	if json.Unmarshal([]byte(x.args), &args) != nil {
		return nil
	}
	var receipt struct{ Results []lookupResult }
	if strings.HasSuffix(name, "_batch") {
		if len(args.Items) == 0 || len(args.Items) > archive.MaxSearchBatchItems || json.Unmarshal([]byte(text), &receipt) != nil || len(receipt.Results) != len(args.Items) {
			return nil
		}
	} else {
		args.Items = []requestItem{args.requestItem}
		var item lookupResult
		var target any = &item.Page
		if search {
			target = &item.Hits
		}
		if json.Unmarshal([]byte(text), target) != nil {
			return nil
		}
		receipt.Results = []lookupResult{item}
	}
	found := false
	for i, row := range receipt.Results {
		if row.Error != "" || !search && row.Truncated {
			return nil
		}
		for _, hit := range row.Hits {
			found = found || hit.Ref != ""
		}
		if !search && (row.Page == nil || row.Page.Ref != args.Items[i].Ref || row.Page.Offset != args.Items[i].Offset) {
			return nil
		}
	}
	if search && !found {
		return nil
	}
	return receipt.Results
}

// A slice cannot authenticate itself by digest. Verify its exact UTF-8 byte
// range and pagination metadata against this session's live original.
func verifiedSlice(ctx context.Context, store *archive.Store, session string, p *archive.Page) bool {
	if store == nil || p.Offset < 0 || p.Total < len(p.Text) || p.Offset > p.Total-len(p.Text) {
		return false
	}
	page, err := store.ReadPage(ctx, session, p.Ref, p.Offset, max(utf8.UTFMax, len(p.Text)))
	return err == nil && page == *p
}

func (r request) retrievalFeedback(ctx context.Context, store *archive.Store, session string) RetrievalFeedback {
	feedback := RetrievalFeedback{Reason: "insufficient"}
	// Bound both the history horizon and the amount of receipt decoding.
	var recent [8]*exchange
	start := len(recent)
	for i := len(r.results) - 1; i >= max(0, len(r.results)-128) && start > 0; i-- {
		x := r.results[i]
		switch strings.TrimPrefix(x.qualifiedTool(), "functions.") {
		case "foldport_retrieve", "foldport_retrieve_batch", "foldport_expand",
			"foldport_search", "foldport_search_batch", "search_context", "search_context_batch":
			start--
			recent[start] = x
		}
	}
	var reference func(archive.Original) (string, error)
	type span struct{ start, end int }
	seen := make(map[string][]span)
	var costs [3]int
	var streak int
	searched := false
	for _, x := range recent[start:] {
		name := strings.TrimPrefix(x.qualifiedTool(), "functions.")
		search := strings.Contains(name, "search")
		rows := lookupReceipt(x, name, search)
		if len(rows) == 0 || search && searched {
			streak, feedback.Reason = 0, "miss_or_retry"
		}
		searched = search
		if search || len(rows) == 0 {
			continue
		}
		cost := 0
		for _, row := range rows {
			p := row.Page
			cost += len(p.Text)
			if cost > readBudget || p.Text == "" || p.Kind == "" || p.UpstreamIncomplete {
				cost = 0
				break
			}
			if p.Offset != 0 || p.Total != len(p.Text) {
				if !verifiedSlice(ctx, store, session, p) {
					cost = 0
					break
				}
				continue
			}
			if reference == nil {
				reference = archive.OriginalRefs(ctx, session)
			}
			id, err := reference(archive.Original{Kind: p.Kind, Text: p.Text})
			if err != nil || id != p.Ref || p.Next != 0 || archive.ArchivedToolIncomplete(p.Kind, p.Text) {
				cost = 0
				break
			}
		}
		if cost == 0 {
			streak, feedback.Reason = 0, "unverified_or_costly"
			continue
		}
		fresh, repeated := false, false
		for _, row := range rows {
			p := row.Page
			part := span{p.Offset, p.Offset + len(p.Text)}
			prior := seen[p.Ref]
			fresh = fresh || len(prior) == 0
			for _, old := range prior {
				if part.start < old.end && old.start < part.end {
					repeated = true
					break
				}
			}
			seen[p.Ref] = append(prior, part)
		}
		if repeated {
			// Protect the recovery already on this branch. Never inject a copy
			// from the database or grant access based on a past receipt.
			if len(feedback.Protected) == 2 {
				feedback.Protected = feedback.Protected[1:]
			}
			feedback.Protected = append(feedback.Protected, x.resultIndex)
			streak, feedback.Reason = 0, "repeated"
			continue
		}
		// Disjoint pages add to the recovery cost without earning another
		// independent success or interrupting the streak.
		if !fresh {
			if streak > 0 {
				costs[(streak-1)%len(costs)] += cost
			}
			continue
		}
		costs[streak%len(costs)] = cost
		streak++
	}
	if streak >= len(costs) {
		feedback.Early = costs[0]+costs[1]+costs[2] <= streakBudget
		feedback.Reason = "costly"
		if feedback.Early {
			feedback.Reason = "verified_reads"
		}
	}
	return feedback
}
