package pluginrt

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// ToolRecovery is a machine-readable action. Arguments are present only when
// the server can supply a complete, safe retry for the named tool.
type ToolRecovery struct {
	Action    string         `json:"action"`
	Tool      string         `json:"tool,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

type ToolInputError struct {
	Code     string        `json:"code"`
	Message  string        `json:"-"`
	Recovery *ToolRecovery `json:"recovery,omitempty"`
	Incident bool          `json:"-"`
}

func (e *ToolInputError) Error() string { return e.Message }

// ReportToolError classifies tool input separately from service failures.
// The model sees the same error text whether or not analytics can be written.
func (c *Call) ReportToolError(ctx context.Context, operation string, err error) (*ToolInputError, int64) {
	var input *ToolInputError
	if errors.As(err, &input) {
		if input.Incident {
			return input, c.RecordFailure(ctx, operation, "Recently issued Foldport reference unavailable", input.Message)
		}
		c.RecordToolMisuse(ctx, operation, input.Code)
		return input, 0
	}
	if errors.Is(err, context.Canceled) {
		return nil, 0
	}
	return nil, c.RecordFailure(ctx, operation, "Tool execution failed", "")
}

func (c *Call) RecordToolMisuse(ctx context.Context, operation, code string) {
	if c == nil || c.Tickets == nil || c.Session == "" || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	if err := c.Tickets.RecordToolMisuse(ctx, c.Session, operation, code); err != nil {
		slog.WarnContext(ctx, "record Foldport tool misuse", "operation", operation, "code", code, "error", err)
	}
}

func (c *Call) RecordToolRecovery(ctx context.Context, operation string) {
	if c == nil || c.Tickets == nil || c.Session == "" || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	if err := c.Tickets.RecordToolRecovery(ctx, c.Session, operation); err != nil {
		slog.WarnContext(ctx, "record Foldport tool recovery", "operation", operation, "error", err)
	}
}
