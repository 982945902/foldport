package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"foldport/internal/native"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	"foldport/internal/shared"
	"foldport/internal/tickets"
)

type generation struct {
	profiles                     map[string]*pluginrt.Profile
	groups                       map[string]bool
	defaultProfile, defaultGroup string
	resources                    pluginrt.Resources
	signals                      native.Client
	active                       sync.WaitGroup
	number                       uint64
}

func (g *generation) close() {
	if g.number != 0 {
		for _, p := range g.profiles {
			p.Notify(context.Background(), "profile.stop", nil)
		}
	}
	g.resources.Close()
	g.signals.Close()
}

type Server struct {
	config, state string
	registry      pluginrt.Registry
	reload        sync.Mutex
	mu            sync.Mutex
	current       *generation
	profiles      profileSettings
	retired       sync.WaitGroup
	closed        bool
	sessionClaims map[string]int

	tickets        *tickets.Store
	ticketRequests sync.WaitGroup
}

func Open(config, state string, registry pluginrt.Registry) (*Server, error) {
	settings, err := loadProfileSettings(state)
	if err != nil {
		return nil, err
	}
	store, err := tickets.Open(filepath.Join(state, "tickets.sqlite"))
	if err != nil {
		return nil, fmt.Errorf("open ticket store: %w", err)
	}
	s := &Server{config: config, state: state, registry: registry, profiles: settings, tickets: store}
	if err := s.Reload(); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return s, nil
}

func (s *Server) Reload() error {
	s.reload.Lock()
	defer s.reload.Unlock()
	if s.closed {
		return errors.New("gateway closed")
	}
	g, err := build(s.config, s.state, s.registry)
	if err != nil {
		return err
	}
	if err := s.profiles.validate(g); err != nil {
		g.close()
		return err
	}
	for _, p := range g.profiles {
		p.Notify(context.Background(), "profile.start", nil)
	}
	s.mu.Lock()
	old := s.current
	g.number = 1
	if old != nil {
		g.number = old.number + 1
	}
	s.current = g
	s.mu.Unlock()
	if old != nil {
		s.retired.Add(1)
		go func() { defer s.retired.Done(); old.active.Wait(); old.close() }()
	}
	return nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == profileSettingsEndpoint {
		s.serveProfileSettings(w, r)
		return
	}
	if r.URL.Path == ticketsEndpoint || strings.HasPrefix(r.URL.Path, ticketsEndpoint+"/") {
		s.serveTickets(w, r)
		return
	}
	s.mu.Lock()
	g := s.current
	settings := s.profiles
	if g != nil {
		g.active.Add(1)
	}
	s.mu.Unlock()
	if g == nil {
		http.Error(w, "gateway closing", 503)
		return
	}
	defer g.active.Done()
	if r.Method == "GET" && r.URL.Path == "/_foldport/health" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"generation":%d}`, g.number)
		return
	}
	if r.URL.Path == sessionBackupEndpoint {
		s.serveSessionBackup(w, r, g)
		return
	}
	if id := sessionID(r.Header); id != "" && len(id) <= 1024 {
		if !s.claimSession(id, false) {
			http.Error(w, "session is undergoing backup maintenance", http.StatusConflict)
			return
		}
		defer s.releaseSession(id)
	}
	if r.URL.Path == ompHandoffSourceEndpoint {
		s.serveOMPHandoffSource(w, r, g, settings)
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
	w.Header().Set("X-Foldport-Profile", sel.Profile)
	w.Header().Set("X-Foldport-Storage-Group", sel.Group)
	if sel.Exclusive {
		w.Header().Set("X-Foldport-Storage-Strategy", "exclusive")
	}
	runID := takeOMPRunID(r, sel.Session)
	call := &pluginrt.Call{Session: sel.Session, Profile: sel.Profile, Group: sel.Group, ExclusiveArchive: sel.Exclusive, Header: r.Header}
	if keys := r.Header.Values("X-Foldport-Share-Key"); len(keys) != 0 {
		r.Header.Del("X-Foldport-Share-Key")
		if len(keys) == 1 && len(keys[0]) >= 32 && pluginrt.LocalRequest(r) && r.Method == "POST" && r.URL.Path == "/mcp" && ompwire.HandoffSession(r.Header) == sel.Session && len(r.Header.Values("X-Foldport-Stateless")) == 0 && len(r.Header.Values("X-Foldport-Parent-Session")) == 0 && len(r.Header.Values("X-Foldport-Request-Kind")) == 0 {
			call.Set(shared.RequestKey{}, sha256.Sum256([]byte(keys[0])))
		}
	}
	if sel.Session != "" {
		var requestID [12]byte
		if _, err := rand.Read(requestID[:]); err != nil {
			log.Printf("allocate Foldport request ID: %v", err)
			http.Error(w, "request setup failed", http.StatusInternalServerError)
			return
		}
		call.RequestID = hex.EncodeToString(requestID[:])
		w.Header().Set("X-Foldport-Request-ID", call.RequestID)
		call.Tickets = s.tickets
	}
	w = trackResponseFailures(w, r, call)
	ctx := g.signals.Request(r.Context(), call.RequestID, call.Session, runID)
	g.profiles[sel.Profile].ServeHTTP(w, r.WithContext(pluginrt.WithCall(ctx, call)))
}

// Consume the private header before plugins and relay, even on builds without
// telemetry. Upstream session and cache keys do not identify an OMP session.
func takeOMPRunID(r *http.Request, session string) string {
	const header = "X-Foldport-Omp-Run-Id"
	h := r.Header
	runs := h.Values(header)
	if len(runs) == 0 {
		return ""
	}
	h.Del(header)
	if len(runs) != 1 || session == "" || r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || !pluginrt.LocalRequest(r) {
		return ""
	}
	owners, kinds := h.Values("X-Foldport-Session"), h.Values("X-Foldport-Request-Kind")
	if len(owners) != 1 || owners[0] != session || len(kinds) != 1 || kinds[0] != "main" ||
		len(h.Values("X-Foldport-Stateless")) != 0 || len(h.Values("X-Foldport-Parent-Session")) != 0 ||
		strings.HasPrefix(session, "omp-side-") || strings.HasPrefix(session, "omp-advisor-") {
		return ""
	}
	if host := h.Values("X-Bili-Plugin-Conversation"); len(host) != 0 && (len(host) != 1 || host[0] != session) {
		return ""
	}
	return runs[0]
}

func (s *Server) Close() {
	s.reload.Lock()
	defer s.reload.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.mu.Lock()
	g := s.current
	s.current = nil
	s.mu.Unlock()
	if g != nil {
		g.active.Wait()
		g.close()
	}
	s.retired.Wait()
	s.ticketRequests.Wait()
	if s.tickets != nil {
		if err := s.tickets.Close(); err != nil {
			log.Printf("close ticket store: %v", err)
		}
	}
}
