package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"foldport/internal/pluginrt"
	"foldport/internal/tickets"
	"foldport/internal/workflow"
)

const ticketTarget = "tickets.submit"
const requestTarget = "tickets.request"

func registerTicketTool(h pluginrt.Host) error {
	if err := registerTicketSubmission(h, pluginrt.Tool{
		Name: "foldport_submit_ticket", Target: ticketTarget, Approval: "write",
		Description: "Report an unresolved failure in this conversation to the Foldport Dashboard. Include the failing operation, a short symptom, and useful evidence such as error codes or offer references. The conversation is attached automatically. Reuse an existing ticket number if the failure already returned one. Omit credentials and full request bodies.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"operation":{"type":"string","minLength":1,"maxLength":128},"summary":{"type":"string","minLength":1,"maxLength":256},"details":{"type":"string","maxLength":1024}},"required":["operation","summary"],"additionalProperties":false}`),
	}, tickets.IncidentKind); err != nil {
		return err
	}
	return registerTicketSubmission(h, pluginrt.Tool{
		Name: "foldport_submit_request", Target: requestTarget, Approval: "write",
		Description: "Submit a feature request or workflow pain point to the Foldport Dashboard. Include a short title, what happens today, and what would help. The current conversation is attached automatically. Omit credentials and full request bodies.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string","minLength":1,"maxLength":256},"details":{"type":"string","minLength":1,"maxLength":1024}},"required":["summary","details"],"additionalProperties":false}`),
	}, tickets.RequestKind)
}

func registerTicketSubmission(h pluginrt.Host, tool pluginrt.Tool, kind string) error {
	if err := h.Kernel(pluginrt.Kernel{
		Name:        tool.Target,
		Description: tool.Description,
		Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			if c.Tickets == nil || c.Session == "" {
				return nil, pluginrt.Errorf(http.StatusServiceUnavailable, "ticket store unavailable for this conversation")
			}
			var input struct {
				Operation string `json:"operation"`
				Summary   string `json:"summary"`
				Details   string `json:"details"`
			}
			if err := pluginrt.Decode(args, &input); err != nil {
				return nil, err
			}
			ticket, err := c.Tickets.Report(ctx, tickets.Report{
				Session: c.Session, Group: c.Group, Profile: c.Profile, Kind: kind, Source: "manual",
				Operation: input.Operation, Summary: input.Summary, Details: input.Details,
			})
			if err != nil {
				return nil, err
			}
			return json.Marshal(struct {
				ID     int64  `json:"ticket_id"`
				Status string `json:"status"`
			}{ticket.ID, ticket.Status})
		},
	}); err != nil {
		return err
	}
	return h.Tool(tool)
}

func trackToolRecovery(target string) bool {
	switch target {
	case ticketTarget, requestTarget, "history.submit_summary", "archive.retrieve.batch", "archive.search.batch", "archive.search.context.batch":
		return false // batch handlers track whole-batch success themselves
	default:
		return true
	}
}

func ticketToolError(ctx context.Context, call *pluginrt.Call, tool pluginrt.Tool, err error) string {
	if tool.Target == ticketTarget || tool.Target == requestTarget {
		return err.Error()
	}
	text := err.Error()
	var validation *pluginrt.ToolInputError
	if tool.Target == "history.compress" && !errors.As(err, &validation) {
		// The legacy tool still uses the original plain-text validation API.
		var code string
		switch {
		case strings.HasPrefix(text, "copy both full hashed refs"):
			code = "invalid_compression_range"
		case strings.HasPrefix(text, "fold range is stale"):
			code = "ineligible_compression_range"
		case strings.HasPrefix(text, "fold range overlaps"), strings.HasPrefix(text, "submitted fold ranges overlap"),
			strings.HasPrefix(text, "fold summary must be smaller"), strings.HasPrefix(text, "each summary must contain"),
			strings.HasPrefix(text, "the submitted summaries need at least"):
			code = "invalid_compression_summary"
		}
		if code != "" {
			err = &pluginrt.ToolInputError{Code: code, Message: text,
				Recovery: &pluginrt.ToolRecovery{Action: "use_current_offer"}}
		}
	}
	input, id := call.ReportToolError(ctx, tool.Name, err)
	if input != nil {
		receipt, _ := json.Marshal(input)
		text += "\n" + string(receipt)
	}
	if id != 0 {
		return fmt.Sprintf("%s\nFoldport ticket #%d", text, id)
	}
	return text
}
