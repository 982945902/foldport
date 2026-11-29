package plugins

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"foldport/internal/archive"
	"foldport/internal/contextops"
	"foldport/internal/gateway"
)

type responses struct {
	relay         http.Handler
	archive       *archivePolicy
	dag           *dag
	contextTokens int
	maxBodyBytes  int64
}

func mountResponses(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
	cfg := struct {
		Route         string `json:"route"`
		ContextTokens int    `json:"context_tokens"`
		MaxBodyBytes  int64  `json:"max_body_bytes"`
	}{"/v1/responses", 131072, 64 << 20}
	if err := gateway.Decode(raw, &cfg); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(cfg.Route, "/") || cfg.ContextTokens <= 0 || cfg.MaxBodyBytes <= 0 {
		return nil, errors.New("responses requires an absolute route and positive context_tokens and max_body_bytes")
	}
	h := &responses{relay: m.Relay, contextTokens: cfg.ContextTokens, maxBodyBytes: cfg.MaxBodyBytes}
	m.OnReady(func() error {
		h.archive, _ = m.Lookup(archiveKey).(*archivePolicy)
		h.dag, _ = m.Lookup("dag").(*dag)
		return nil
	})
	return nil, m.Handle("POST "+cfg.Route, h)
}

func (h *responses) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.archive == nil && h.dag == nil {
		h.relay.ServeHTTP(w, r)
		return
	}
	s := gateway.Selected(r)
	var store *archive.Store
	var ttl time.Duration
	if h.archive != nil {
		var ok bool
		store, s, ok = h.archive.selected(w, r)
		if !ok {
			return
		}
		ttl = h.archive.ttl
	}
	body, ok := readRequest(w, r, h.maxBodyBytes)
	if !ok {
		return
	}
	turn, err := contextops.NewTurn(body, s.Session, store, ttl)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if store != nil && h.archive.promoteLive {
		err = store.Promote(r.Context(), s.Session)
	}
	if err == nil {
		err = turn.Capture(r.Context())
	}
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("archive capture in group %s: %v", s.Group, err)
			http.Error(w, "archive commit failed", http.StatusServiceUnavailable)
		}
		return
	}
	if h.dag != nil {
		results, source, err := h.dag.run(r.Context(), turn, h.contextTokens)
		if r.Context().Err() != nil {
			return
		}
		if err == nil {
			body, err = turn.Apply(results, h.contextTokens)
		}
		if err != nil {
			log.Printf("workflow for profile %s: %v", s.Profile, err)
			http.Error(w, "context workflow failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Foldport-Plan", source)
		w.Header().Set("X-Foldport-Nodes", strconv.Itoa(len(results)))
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	for _, k := range []string{"Content-Length", "Content-Encoding", "Content-MD5", "Content-Digest", "Digest"} {
		r.Header.Del(k)
	}
	h.relay.ServeHTTP(w, r)
}

func readRequest(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	defer r.Body.Close()
	wire := http.MaxBytesReader(w, r.Body, limit)
	var input io.Reader = wire
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		reader, err := gzip.NewReader(wire)
		if err != nil {
			http.Error(w, "invalid gzip request", http.StatusBadRequest)
			return nil, false
		}
		defer reader.Close()
		input = http.MaxBytesReader(w, reader, limit)
	default:
		http.Error(w, "unsupported request content encoding", http.StatusUnsupportedMediaType)
		return nil, false
	}
	body, err := io.ReadAll(input)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "request body exceeds max_body_bytes", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid request body", http.StatusBadRequest)
		}
		return nil, false
	}
	return body, true
}
