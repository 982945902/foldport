package recall

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"foldport/internal/jev"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
)

// OMP owns the journal. Only score the supplied passages, without looking up
// a session archive or persisting the question, notes or model response.
func (rank *reranker) memoryEndpoint(route pluginrt.Route) (http.Handler, error) {
	if route.Workflow != "" {
		return nil, errors.New("recall.memory_rank does not take a workflow")
	}
	return http.HandlerFunc(rank.scoreNotes), nil
}

func readMemoryRequest(w http.ResponseWriter, r *http.Request, input any) *pluginrt.Call {
	w.Header().Set("Cache-Control", "no-store")
	if !pluginrt.LocalRequest(r) {
		http.Error(w, "local OMP endpoint", http.StatusForbidden)
		return nil
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil
	}
	call := pluginrt.FromContext(r.Context())
	if call == nil || call.Session == "" || ompwire.HandoffSession(r.Header) != call.Session || r.Header.Get("X-Foldport-Stateless") != "" {
		http.Error(w, "explicit OMP session required", http.StatusBadRequest)
		return nil
	}
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil || pluginrt.Decode(body, input) != nil {
		http.Error(w, "invalid memory request", http.StatusBadRequest)
		return nil
	}
	return call
}

func (rank *reranker) scoreNotes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query    string   `json:"query"`
		Passages []string `json:"passages"`
	}
	if readMemoryRequest(w, r, &req) == nil {
		return
	}
	if strings.TrimSpace(req.Query) == "" || len(req.Query) > 2048 || len(req.Passages) == 0 || len(req.Passages) > rankPool {
		http.Error(w, "invalid memory query or candidate count", http.StatusBadRequest)
		return
	}
	for _, passage := range req.Passages {
		if strings.TrimSpace(passage) == "" || len(passage) > 2048 {
			http.Error(w, "invalid memory passage", http.StatusBadRequest)
			return
		}
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 1200*time.Millisecond)
	defer cancel()
	scores, err := jev.ScoreEvidence(ctx, rank.model, req.Query, req.Passages)
	if err != nil || ctx.Err() != nil {
		rank.model.Log(r.Context(), "memory_recall", "lexical_fallback", time.Since(start))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	rank.model.Log(r.Context(), "memory_recall", "scored", time.Since(start))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(scores)
}
