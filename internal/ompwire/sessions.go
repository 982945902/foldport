package ompwire

import (
	"net/http"
	"sync"
)

// MainRequest excludes side requests, subagents with a parent and ambiguous labels.
func MainRequest(h http.Header) bool {
	kinds := h.Values("X-Foldport-Request-Kind")
	return len(kinds) == 1 && kinds[0] == "main" && len(h.Values("X-Foldport-Stateless")) == 0 && len(h.Values("X-Foldport-Parent-Session")) == 0
}

// RecentSessions bounds disposable, per-profile state. Eviction only loses
// a comparison baseline. In-flight users keep their own pointer until done.
type RecentSessions[T any] struct {
	mu    sync.Mutex
	tick  uint64
	slots [32]struct {
		group, session string
		used           uint64
		value          *T
	}
}

func (c *RecentSessions[T]) Get(group, session string) *T {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tick++
	oldest := &c.slots[0]
	for i := range c.slots {
		s := &c.slots[i]
		if s.value == nil {
			oldest = s
			break
		}
		if s.session == session && s.group == group {
			s.used = c.tick
			return s.value
		}
		if s.used < oldest.used {
			oldest = s
		}
	}
	oldest.session, oldest.group, oldest.used, oldest.value = session, group, c.tick, new(T)
	return oldest.value
}
