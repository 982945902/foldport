package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
)

type generation struct {
	profiles                     map[string]*Mount
	groups                       map[string]bool
	defaultProfile, defaultGroup string
	resources                    map[string]io.Closer
	closers                      []io.Closer
	active                       sync.WaitGroup
	number                       uint64
}

func (g *generation) close() {
	for i := len(g.closers) - 1; i >= 0; i-- {
		if err := g.closers[i].Close(); err != nil {
			log.Print(err)
		}
	}
}

type Server struct {
	config, state string
	registry      Registry
	reload        sync.Mutex
	mu            sync.Mutex
	current       *generation
	retired       sync.WaitGroup
	closed        bool
}

func Open(config, state string, registry Registry) (*Server, error) {
	s := &Server{config: config, state: state, registry: registry}
	if err := s.Reload(); err != nil {
		return nil, err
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
	s.mu.Lock()
	g := s.current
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
	sel, status, err := g.selectSession(s.state, r.Header)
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
	g.profiles[sel.Profile].mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sel)))
}

func (s *Server) Close() {
	s.reload.Lock()
	defer s.reload.Unlock()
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
}
