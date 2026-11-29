package plugins

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/history"
)

const archiveKey = "archive"

type archivePolicy struct {
	groups      *archive.Groups
	ttl         time.Duration
	promoteLive bool
}

func mountArchive(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
	var cfg struct {
		Retention   string `json:"retention"`
		PromoteLive bool   `json:"promote_live,omitempty"`
	}
	if err := gateway.Decode(raw, &cfg); err != nil {
		return nil, err
	}
	ttl, err := time.ParseDuration(cfg.Retention)
	if err != nil || ttl < 0 {
		return nil, errors.New("set retention to a duration such as 48h or 0s for permanent storage")
	}
	if cfg.PromoteLive && ttl != 0 {
		return nil, errors.New("promote_live requires permanent retention")
	}
	pool, err := m.Shared(archiveKey, func() (io.Closer, error) { return archive.OpenGroups(m.StateDir, m.Groups) })
	if err != nil {
		return nil, err
	}
	return nil, m.Provide(archiveKey, &archivePolicy{pool.(*archive.Groups), ttl, cfg.PromoteLive})
}

func (a *archivePolicy) selected(w http.ResponseWriter, r *http.Request) (*archive.Store, gateway.Selection, bool) {
	s := gateway.Selected(r)
	if s.Session == "" {
		http.Error(w, "archive access requires X-Foldport-Session or a client conversation header", http.StatusBadRequest)
		return nil, s, false
	}
	store, ok := a.groups.Store(s.Group)
	if !ok {
		http.Error(w, "storage group unavailable", http.StatusConflict)
	}
	return store, s, ok
}

// A read API is mounted only when the corresponding operation specifies a route.
func readArchive(a *archivePolicy, op string, w http.ResponseWriter, r *http.Request) {
	store, s, ok := a.selected(w, r)
	if !ok {
		return
	}
	var value any
	var err error
	q := r.URL.Query()
	switch op {
	case "search":
		query := q.Get("q")
		if len(query) > 8192 || len(strings.Fields(query)) == 0 || len(strings.Fields(query)) > 32 {
			http.Error(w, "q must contain 1 to 32 search terms", http.StatusBadRequest)
			return
		}
		limit := 10
		if text := q.Get("limit"); text != "" {
			limit, err = strconv.Atoi(text)
			if err != nil || limit < 1 || limit > 100 {
				http.Error(w, "limit must be 1 to 100", 400)
				return
			}
		}
		value, err = store.Search(r.Context(), s.Session, query, limit)
	case "retrieve", "expand":
		ref := q.Get("ref")
		if ref == "" {
			http.Error(w, "missing ref", 400)
			return
		}
		if op == "expand" {
			var items []json.RawMessage
			items, err = history.Expand(r.Context(), store, s.Session, ref)
			value = struct {
				Ref   string            `json:"ref"`
				Items []json.RawMessage `json:"items"`
			}{ref, items}
		} else {
			value, err = store.Get(r.Context(), s.Session, ref)
		}
	default:
		err = fmt.Errorf("unknown archive API %q", op)
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("%s: %v", op, err)
		http.Error(w, "archive read failed", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("archive response: %v", err)
	}
}
