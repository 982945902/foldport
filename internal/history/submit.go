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
	return store.CommitHistoryOffer(ctx, session, ttl, offerID, archive.FoldSubmission{
		Topic: topic, Summary: summary, MessageBytes: len(authoredMessage(exampleRef, topic, summary)),
		DeferApply: policy.BatchApplySubmitted,
	})
}
