package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"foldport/internal/pluginrt"
	"foldport/internal/tickets"
)

const ticketsEndpoint = "/_foldport/tickets"

func (s *Server) serveTickets(w http.ResponseWriter, r *http.Request) {
	if !pluginrt.LocalRequest(r) {
		http.Error(w, "local tickets endpoint", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	s.mu.Lock()
	open := s.current != nil
	if open {
		s.ticketRequests.Add(1)
	}
	s.mu.Unlock()
	if !open {
		http.Error(w, "gateway closing", http.StatusServiceUnavailable)
		return
	}
	defer s.ticketRequests.Done()

	if r.URL.Path == ticketsEndpoint {
		switch r.Method {
		case http.MethodGet:
			s.listTickets(w, r)
		case http.MethodPost:
			s.createFeatureRequest(w, r)
		default:
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPatch {
		w.Header().Set("Allow", "GET, PATCH")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, ticketsEndpoint+"/"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid ticket ID", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodGet {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		ticket, err := s.tickets.Get(ctx, id)
		writeTicketResponse(w, ticket, err)
		return
	}
	s.updateTicket(w, r, id)
}

func (s *Server) listTickets(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 4096 {
		http.Error(w, "invalid ticket filters", http.StatusBadRequest)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid ticket filters", http.StatusBadRequest)
		return
	}
	filter := tickets.Filter{Status: query.Get("status"), Session: query.Get("session"), Kind: query.Get("kind")}
	if query.Has("before") {
		filter.Before, err = strconv.ParseInt(query.Get("before"), 10, 64)
		if err != nil || filter.Before <= 0 {
			http.Error(w, "invalid ticket cursor", http.StatusBadRequest)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	page, err := s.tickets.List(ctx, filter)
	writeTicketResponse(w, page, err)
}

func (s *Server) createFeatureRequest(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Summary string `json:"summary"`
		Details string `json:"details"`
	}
	if !decodeTicketJSON(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	ticket, err := s.tickets.Report(ctx, tickets.Report{
		Kind: tickets.RequestKind, Summary: input.Summary, Details: input.Details, Source: "dashboard",
	})
	writeTicketResponse(w, ticket, err)
}

func (s *Server) updateTicket(w http.ResponseWriter, r *http.Request, id int64) {
	var update struct {
		Status string          `json:"status"`
		Note   json.RawMessage `json:"note"`
	}
	if !decodeTicketJSON(w, r, &update) {
		return
	}
	var note *string
	if len(update.Note) != 0 && (json.Unmarshal(update.Note, &note) != nil || note == nil) {
		http.Error(w, "invalid ticket note", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	ticket, err := s.tickets.Update(ctx, id, update.Status, note)
	writeTicketResponse(w, ticket, err)
}

func decodeTicketJSON(w http.ResponseWriter, r *http.Request, input any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(input) != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid ticket JSON", http.StatusBadRequest)
		return false
	}
	return true
}

func writeTicketResponse(w http.ResponseWriter, value any, err error) {
	switch {
	case errors.Is(err, tickets.ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, tickets.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, tickets.ErrConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "ticket storage timed out", http.StatusServiceUnavailable)
	case err != nil:
		log.Printf("ticket storage: %v", err)
		http.Error(w, "ticket storage unavailable", http.StatusInternalServerError)
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(value); err != nil {
			log.Printf("ticket response: %v", err)
		}
	}
}
