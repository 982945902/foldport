//go:build agent_telemetry

package native

import (
	"context"
	"strconv"
	"time"

	telemetry "agent-telemetry/sdk/go"
)

func (r *request) emit(name string, fields map[string]any) {
	if r.id != "" {
		fields["request_id"] = r.id
	}
	r.sdk.Event(r.ids, name, fields)
}

func Offers(ctx context.Context, offers int) {
	if r := current(ctx); r != nil && offers > 0 {
		r.emit(telemetry.EventFoldportOffersIssued, map[string]any{"offers": offers})
	}
}

func Applied(ctx context.Context, folds int, reason string) {
	if r := current(ctx); r != nil && folds > 0 {
		r.emit(telemetry.EventFoldportSummaryApplied, map[string]any{"folds": folds, "reason": reason})
	}
}

// Provider receives internal operation/result labels and configured model IDs.
func Provider(ctx context.Context, operation, result, provider, model string, elapsed time.Duration) {
	if r := current(ctx); r != nil {
		fields := map[string]any{"operation": operation, "result": result, "duration_ms": elapsed.Milliseconds()}
		if token.MatchString(provider) {
			fields["provider"] = provider
		}
		if token.MatchString(model) {
			fields["model"] = model
		}
		r.emit(telemetry.EventFoldportProviderCall, fields)
	}
}

// Relay observes headers only. The relay model comes from the request body
// and never crosses this boundary.
func Relay(ctx context.Context, provider string, status int) {
	if r := current(ctx); r != nil {
		result := "transport_error"
		if status != 0 {
			result = "http_" + strconv.Itoa(status)
		}
		fields := map[string]any{"operation": "relay", "result": result}
		if token.MatchString(provider) {
			fields["provider"] = provider
		}
		r.emit(telemetry.EventFoldportProviderCall, fields)
	}
}

// Finished reports the terminal outcome independently of the relay HTTP status.
// Missing usage is not a miss. Experimental events accept only numbers and booleans.
func Finished(ctx context.Context, successful bool, cachedTokens *int64) {
	if r := current(ctx); r != nil {
		result := "failed"
		if successful {
			result = "completed"
		}
		r.emit(telemetry.EventFoldportProviderCall, map[string]any{"operation": "responses", "result": result})
		if successful && cachedTokens != nil && *cachedTokens >= 0 {
			r.sdk.Event(r.ids, "experimental.foldport.cache", map[string]any{"hit": *cachedTokens > 0})
		}
	}
}
