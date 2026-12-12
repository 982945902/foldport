package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	"foldport/internal/promptstats"
)

const ompHandoffSourceEndpoint = "/_foldport/omp/handoff-source"

func (s *Server) serveOMPHandoffSource(w http.ResponseWriter, r *http.Request, g *generation, settings profileSettings) {
	if !pluginrt.LocalRequest(r) {
		http.Error(w, "local OMP handoff endpoint", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	boundary := ""
	if values, ok := r.URL.Query()["boundary"]; ok {
		if len(values) != 1 || !ompwire.ValidEntryID(values[0]) {
			http.Error(w, "invalid OMP branch boundary", http.StatusBadRequest)
			return
		}
		boundary = values[0]
	}
	if ompwire.HandoffSession(r.Header) == "" || r.Header.Get("X-Foldport-Stateless") == "1" {
		http.Error(w, "OMP handoff requires an explicit session", http.StatusBadRequest)
		return
	}
	sel, status, err := g.selectSession(s.state, r.Header, settings)
	if err != nil {
		if status >= 500 {
			log.Print(err)
			http.Error(w, "session storage unavailable", status)
		} else {
			http.Error(w, err.Error(), status)
		}
		return
	}
	store, _ := g.resources.LookupShared("responses", promptstats.Resource).(*promptstats.Store)
	if store == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	source, err := store.ReadHandoffSource(ctx, sel.Group, sel.Session, boundary)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		w.WriteHeader(http.StatusNoContent)
	case err != nil:
		log.Printf("read OMP handoff source: %v", err)
		http.Error(w, "OMP handoff source unavailable", http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(source); err != nil {
			log.Printf("write OMP handoff source: %v", err)
		}
	}
}
