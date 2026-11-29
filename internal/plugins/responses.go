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
	"foldport/internal/history"
	"foldport/internal/jev"
)

type responses struct {
	relay         http.Handler
	archive       *archivePolicy
	dag           *dag
	history       *history.Policy
	jev           *jev.Policy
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
		h.history, _ = m.Lookup("history").(*history.Policy)
		h.jev, _ = m.Lookup("jev").(*jev.Policy)
		return nil
	})
	return nil, m.Handle("POST "+cfg.Route, h)
}

func (h *responses) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Foldport-Stateless") == "1" {
		h.relay.ServeHTTP(w, r)
		return
	}
	native := r.Header.Get("X-Bili-Host-Recovery-Owner") != "" || r.Header.Get("X-Bili-Plugin") == "omp"
	if !native && h.archive == nil && h.dag == nil && h.jev == nil {
		h.relay.ServeHTTP(w, r)
		return
	}
	body, ok := readRequest(w, r, h.maxBodyBytes)
	if !ok {
		return
	}
	inputBytes := len(body)
	var host jev.Host
	if h.jev != nil || native || bytes.Contains(body, []byte(`"biliJev`)) || bytes.Contains(body, []byte(`"biliOmpSyntheticPck"`)) {
		var err error
		body, host, err = jev.StripHost(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	s := gateway.Selected(r)
	if h.jev != nil && !host.Owns(r.Header, s.Session) {
		w.Header().Set("X-Foldport-Jev", "bypass")
		h.forward(w, r, body, inputBytes)
		return
	}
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
	if h.jev != nil {
		body = h.judgedBody(w, r, s, store, ttl, body, host)
	} else if h.archive != nil || h.dag != nil {
		var status int
		var err error
		body, status, err = h.project(w, r, s, store, ttl, body, false)
		if err != nil {
			if r.Context().Err() == nil {
				switch status {
				case http.StatusBadRequest:
					http.Error(w, err.Error(), status)
				case http.StatusServiceUnavailable:
					log.Printf("archive in group %s: %v", s.Group, err)
					http.Error(w, "archive commit failed", status)
				default:
					log.Printf("workflow for profile %s: %v", s.Profile, err)
					http.Error(w, "context workflow failed", status)
				}
			}
			return
		}
	}
	if r.Context().Err() == nil {
		h.forward(w, r, body, inputBytes)
	}
}

func (h *responses) project(w http.ResponseWriter, r *http.Request, s gateway.Selection, store *archive.Store, ttl time.Duration, body []byte, keepTools bool) ([]byte, int, error) {
	turn, err := contextops.NewTurn(body, s.Session, store, ttl)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if store != nil && h.archive.promoteLive {
		err = store.Promote(r.Context(), s.Session)
	}
	if err == nil {
		err = turn.Capture(r.Context())
	}
	if err == nil && h.history != nil {
		var projected []byte
		projected, err = history.Project(r.Context(), store, s.Session, ttl, body, *h.history)
		if err == nil && h.dag != nil && !bytes.Equal(body, projected) {
			turn, err = turn.Projected(projected)
		}
		body = projected
	}
	if err != nil {
		return nil, http.StatusServiceUnavailable, err
	}
	if h.dag != nil {
		if keepTools {
			turn.PreserveToolOutputs()
		}
		results, source, err := h.dag.run(r.Context(), turn, h.contextTokens)
		if r.Context().Err() != nil {
			return nil, 0, r.Context().Err()
		}
		if err == nil {
			body, err = turn.Apply(results, h.contextTokens)
		}
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		w.Header().Set("X-Foldport-Plan", source)
		w.Header().Set("X-Foldport-Nodes", strconv.Itoa(len(results)))
	}
	return body, 0, nil
}

func (h *responses) forward(w http.ResponseWriter, r *http.Request, body []byte, inputBytes int) {
	for _, k := range []string{"X-Bili-Host-Recovery-Owner", "X-Bili-Plugin", "X-Bili-Plugin-Conversation", "X-Bili-Pf-Delta"} {
		r.Header.Del(k)
	}
	w.Header().Set("X-Foldport-Input-Bytes", strconv.Itoa(inputBytes))
	w.Header().Set("X-Foldport-Forwarded-Bytes", strconv.Itoa(len(body)))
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
