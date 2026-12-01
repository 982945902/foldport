package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"foldport/internal/pluginrt"
)

type responsesTicketWriter struct {
	http.ResponseWriter
	ctx   context.Context
	call  *pluginrt.Call
	final bool
}

func trackResponseFailures(w http.ResponseWriter, r *http.Request, call *pluginrt.Call) http.ResponseWriter {
	if call.Tickets == nil || r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
		return w
	}
	return &responsesTicketWriter{ResponseWriter: w, ctx: r.Context(), call: call}
}

func (w *responsesTicketWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responsesTicketWriter) WriteHeader(status int) {
	if status >= 200 && !w.final {
		w.final = true
		if status >= 400 {
			summary := fmt.Sprintf("HTTP %d %s", status, http.StatusText(status))
			if id := w.call.RecordFailure(w.ctx, "POST /v1/responses", summary, ""); id != 0 {
				w.Header().Set("X-Foldport-Ticket", strconv.FormatInt(id, 10))
			}
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responsesTicketWriter) Write(body []byte) (int, error) {
	w.final = true
	return w.ResponseWriter.Write(body)
}
