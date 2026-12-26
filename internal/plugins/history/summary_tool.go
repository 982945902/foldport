package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"foldport/internal/archive"
	folds "foldport/internal/history"
	"foldport/internal/pluginrt"
	"foldport/internal/scoped"
	"foldport/internal/toolresult"
	"foldport/internal/workflow"
)

type summaryResult struct {
	OfferID  string                 `json:"offer_id"`
	Ref      string                 `json:"ref,omitempty"`
	Error    string                 `json:"error,omitempty"`
	TicketID int64                  `json:"ticket_id,omitempty"`
	Status   string                 `json:"status,omitempty"`
	Code     string                 `json:"code,omitempty"`
	Recovery *pluginrt.ToolRecovery `json:"recovery,omitempty"`
}

func registerSummaryTool(h pluginrt.Host, a *scoped.Archive, p folds.Policy, nudges *folds.Nudges) error {
	const target = "history.submit_summary"
	if err := h.Kernel(pluginrt.Kernel{
		Name: target, Description: "Commit summaries for Foldport offer IDs in the current conversation.",
		Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			var input struct {
				Summaries []struct {
					OfferID string `json:"offer_id"`
					Summary string `json:"summary"`
					Topic   string `json:"topic"`
				} `json:"summaries"`
			}
			if err := pluginrt.Decode(args, &input); err != nil {
				return nil, err
			}
			store, err := a.Store(c)
			if err != nil {
				return nil, err
			}
			results := make([]summaryResult, len(input.Summaries))
			committed := false
			rejectedItem := false
			var refs []string
			policy := p.WithSummaryAuditBatch()
			for i, s := range input.Summaries {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				r := &results[i]
				r.OfferID = s.OfferID
				r.Ref, err = folds.SubmitSummary(ctx, store, c.Session, a.TTL, policy, s.OfferID, s.Topic, s.Summary)
				if err != nil {
					var details, batch string
					reason := "submission_failed"
					var rejected *archive.FoldOfferRejection
					switch {
					case errors.Is(err, archive.ErrInvalidOffer):
						reason = "invalid_id"
						r.Error = "Invalid offer ID. Copy the exact case-sensitive ID from the current Foldport offer."
					case errors.As(err, &rejected):
						reason, batch = rejected.Reason, rejected.BatchID
						r.Error = "Offer is no longer active in this conversation. Check the original session and branch, then use an ID for the exact same range."
						details = s.OfferID
						switch reason {
						case "covered":
							r.Error = "Offer is no longer active because this history was already summarized. Skip this ID."
							r.Status = "covered"
							r.Recovery = &pluginrt.ToolRecovery{Action: "skip_offer"}
							continue
						case "expired":
							r.Error = "Offer is no longer active because it expired. Keep the summary. If the original range is still in context, return to that branch and retry the same ID after the next model request validates the history. Otherwise, use an offer for the exact range or summarize the newly offered items."
						case "branch_changed":
							r.Error = "Offer is no longer active for the current history. Use an offer from the current branch. Reuse the summary only if it describes the same items."
						case "issued_offer_missing":
							r.Error = "A recently issued Foldport offer is missing. Use the ticket to report the problem."
						}
					default:
						msg := err.Error()
						if strings.HasPrefix(msg, "summary must contain ") || strings.HasPrefix(msg, "topic must contain ") || strings.HasPrefix(msg, "fold summary must be smaller") || strings.HasPrefix(msg, "fold range overlaps") {
							r.Error = msg
							reason = "summary_rejected"
						} else {
							r.Error = "Foldport could not commit the offered summary."
						}
					}
					rejectedItem = true
					r.Code = reason
					if reason == "issued_offer_missing" || reason == "submission_failed" {
						r.TicketID = c.RecordFailure(ctx, toolresult.SummaryTool, r.Error, details)
						r.Recovery = &pluginrt.ToolRecovery{Action: "use_ticket"}
					} else {
						c.RecordToolMisuse(ctx, toolresult.SummaryTool, reason)
						action := "use_current_offer"
						switch reason {
						case "summary_rejected":
							action = "adjust_summary"
						case "expired":
							action = "retry_after_history_revalidated"
						}
						r.Recovery = &pluginrt.ToolRecovery{Action: action, Tool: toolresult.SummaryTool}
					}
					slog.WarnContext(ctx, "foldport history offer rejected", "request_id", c.RequestID, "batch_id", batch,
						"session", c.Session, "profile", c.Profile, "group", c.Group, "offer_id", details,
						"reason", reason, "ticket_id", r.TicketID)
					continue
				}
				committed = true
				refs = append(refs, r.Ref)
			}
			store.RememberArchiveRefs(ctx, c.Session, refs)
			if committed && !rejectedItem {
				c.RecordToolRecovery(ctx, toolresult.SummaryTool)
			}
			// With notice replay the next verified projection knows whether
			// the submitted ranges cover the batch. An MCP receipt alone can't.
			if p.TokenTrigger && committed && !p.ReplayOfferNotices {
				nudges.Reset(store, c.Session)
			}
			return json.Marshal(struct {
				Results []summaryResult `json:"results"`
			}{results})
		},
	}); err != nil {
		return err
	}
	return h.Tool(pluginrt.Tool{
		Name:        toolresult.SummaryTool,
		Target:      target,
		Approval:    "write",
		Description: fmt.Sprintf("Submit up to %d summaries for short IDs copied from current Foldport offers. Include a concise topic (a few words) unless the byte budget is too tight. Use %d–%d UTF-16 units and the byte budget shown for each ID. Follow each item's recovery action. Skip status=covered and use a new offer for new history.", archive.MaxFoldOfferBatch, p.MinSummaryChars, p.MaxSummaryChars),
		InputSchema: json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"summaries":{"type":"array","minItems":1,"maxItems":%d,"items":{"type":"object","properties":{"offer_id":{"type":"string"},"summary":{"type":"string"},"topic":{"type":"string"}},"required":["offer_id","summary"],"additionalProperties":false}}},"required":["summaries"],"additionalProperties":false}`, archive.MaxFoldOfferBatch)),
	})
}
