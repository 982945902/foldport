package pluginrt

import (
	"context"
	"log"
	"time"

	"foldport/internal/tickets"
)

// RecordFailure attaches an operator-visible ticket to a bound call. A failed
// ticket write leaves the caller's original error intact.
func (c *Call) RecordFailure(ctx context.Context, operation, summary, details string) int64 {
	if c == nil || c.Tickets == nil || c.Session == "" || ctx.Err() != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	ticket, err := c.Tickets.Report(ctx, tickets.Report{
		Session: c.Session, Group: c.Group, Profile: c.Profile,
		Operation: operation, Summary: summary, Details: details, Source: "automatic",
	})
	if err != nil {
		log.Printf("record Foldport failure for %s: %v", operation, err)
		return 0
	}
	return ticket.ID
}
