package history

import (
	"context"
	"fmt"
	"strings"
	"time"

	"foldport/internal/archive"
	"foldport/internal/textunit"
)

// SubmitSummary commits one advertised range. Batch callers can report a
// rejected item without rolling back an independently valid one.
func SubmitSummary(ctx context.Context, store *archive.Store, session string, ttl time.Duration, policy Policy, offerID, topic, summary string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if textunit.Len(topic) > 256 {
		return "", fmt.Errorf("topic must contain at most 256 UTF-16 units")
	}
	topic, summary = strings.TrimSpace(topic), strings.TrimSpace(summary)
	if n := textunit.Len(summary); n < policy.MinSummaryChars || n > policy.MaxSummaryChars {
		return "", fmt.Errorf("summary must contain %d–%d UTF-16 units", policy.MinSummaryChars, policy.MaxSummaryChars)
	}
	submission := archive.FoldSubmission{
		Topic: topic, Summary: summary, MessageBytes: len(authoredMessage(exampleRef, topic, summary)),
		DeferApply: policy.BatchApplySubmitted,
	}
	if policy.SummaryGapAudit {
		source := store.HistoryOfferAuditSource(ctx, session, offerID, maxGapSourceBytes)
		policy.auditSubmission(ctx, source, &submission)
	}
	return store.CommitHistoryOffer(ctx, session, ttl, offerID, submission)
}

func (p Policy) auditSubmission(ctx context.Context, source string, f *archive.FoldSubmission) {
	if len(source) < 3 || f.MessageBytes > len(source)-3 {
		return
	}
	candidate := p.auditSummary(ctx, source[1:len(source)-1], f.Topic, f.Summary, func(candidate string) bool {
		return len(authoredMessage(exampleRef, f.Topic, candidate)) <= len(source)-3
	})
	if candidate != f.Summary {
		f.RecordAudit(f.Summary, candidate, len(authoredMessage(exampleRef, f.Topic, candidate)))
	}
}
