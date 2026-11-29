package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/history"
	"foldport/internal/jev"
)

func mountJev(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
	p := jev.DefaultPolicy()
	if err := gateway.Decode(raw, &p); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	m.OnReady(func() error {
		ops, _ := m.Lookup("operations").(bindings)
		if m.Lookup(archiveKey) == nil || ops["retrieve"] == nil || m.Lookup("mcp") == nil {
			return errors.New("jev requires archive, retrieve and mcp for native original recovery")
		}
		return nil
	})
	return nil, m.Provide("jev", &p)
}

// Serialize preparation, not SSE, for the same session across overlapping
// generations. Other sessions and storage groups never wait on its judge.
type turnGate struct {
	done  chan struct{}
	users int
}

var activeTurns = struct {
	sync.Mutex
	m map[string]*turnGate
}{m: make(map[string]*turnGate)}

func enterTurn(ctx context.Context, id string) (func(), error) {
	activeTurns.Lock()
	g := activeTurns.m[id]
	if g == nil {
		g = &turnGate{done: make(chan struct{}, 1)}
		activeTurns.m[id] = g
	}
	g.users++
	activeTurns.Unlock()
	leave := func() {
		activeTurns.Lock()
		g.users--
		if g.users == 0 {
			delete(activeTurns.m, id)
		}
		activeTurns.Unlock()
	}
	select {
	case g.done <- struct{}{}:
		return func() { <-g.done; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

func (h *responses) judgedBody(w http.ResponseWriter, r *http.Request, s gateway.Selection, store *archive.Store, ttl time.Duration, original []byte, host jev.Host) []byte {
	ctx := r.Context()
	leave, err := enterTurn(ctx, s.Session)
	if err != nil {
		return original
	}
	defer leave()
	views, err := jev.Prepare(ctx, store, s.Session, ttl, original, *h.jev, host.OptedIn(r.Header))
	if err == nil && !views.Armed() {
		w.Header().Set("X-Foldport-Jev", "bypass")
		if h.history != nil && h.history.Author == "model" {
			// A model can fold history with Jev opted out. Leave tool views intact.
			projected, err := history.Project(ctx, store, s.Session, ttl, original, *h.history)
			if err == nil {
				return projected
			}
			log.Printf("history projection unavailable in group %s: %v", s.Group, err)
		}
		return original
	}
	if err == nil {
		var projected []byte
		projected, _, err = h.project(w, r, s, store, ttl, original, true)
		if err == nil {
			projected, err = views.Render(projected)
			if err == nil {
				w.Header().Set("X-Foldport-Jev", "inline")
				if views.Count() > 0 {
					w.Header().Set("X-Foldport-Jev", "stored")
				}
				w.Header().Set("X-Foldport-Jev-Refs", strconv.Itoa(views.Count()))
				return projected
			}
		}
	}
	if ctx.Err() == nil {
		log.Printf("Jev projection unavailable in group %s: %v; forwarding originals", s.Group, err)
		if _, pinErr := jev.Prepare(ctx, store, s.Session, ttl, original, *h.jev, false); pinErr != nil {
			log.Printf("Jev full-view pin unavailable in group %s: %v", s.Group, pinErr)
		}
	}
	w.Header().Del("X-Foldport-Plan")
	w.Header().Del("X-Foldport-Nodes")
	w.Header().Set("X-Foldport-Jev", "unconfirmed")
	return original
}
