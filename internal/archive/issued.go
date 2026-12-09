package archive

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

const (
	issuedCapacity = 4096
	issuedLifetime = 10 * time.Minute
)

type issuedKey struct {
	session, ref string
	offer        bool
}

// Recently issued IDs are diagnostic evidence, never authority to read or write.
type issuedIDs struct {
	mu      sync.Mutex
	expires map[issuedKey]int64
	order   []issuedKey
	next    int
}

func (b *issuedIDs) remember(key issuedKey, expires int64) {
	if b.expires == nil {
		b.expires = make(map[issuedKey]int64)
	}
	if _, exists := b.expires[key]; !exists {
		if len(b.order) == issuedCapacity {
			delete(b.expires, b.order[b.next])
			b.order[b.next] = key
			b.next = (b.next + 1) % issuedCapacity
		} else {
			b.order = append(b.order, key)
		}
	}
	b.expires[key] = expires
}

func (b *issuedIDs) live(key issuedKey) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.expires[key] > time.Now().UnixMicro()
}

// RememberArchiveRefs records only live originals in the current storage scope.
// A reference past its actual retention deadline cannot raise a missing-source incident.
func (s *Store) RememberArchiveRefs(ctx context.Context, session string, refs []string) {
	if len(refs) == 0 {
		return
	}
	now := time.Now()
	deadline := now.UnixMicro()
	var pending []string
	s.issued.mu.Lock()
	for _, ref := range refs {
		if s.issued.expires[issuedKey{session: session, ref: ref}] <= deadline {
			pending = append(pending, ref)
		}
	}
	s.issued.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	deadlines := make(map[string]sql.NullInt64, len(pending))
	if err := s.readDeadlines(ctx, session, pending, deadlines); err != nil {
		return
	}
	until := now.Add(issuedLifetime).UnixMicro()
	s.issued.mu.Lock()
	defer s.issued.mu.Unlock()
	for _, ref := range pending {
		deadline, ok := deadlines[ref]
		if !ok || deadline.Valid && deadline.Int64 <= now.UnixMicro() {
			continue
		}
		expires := until
		if deadline.Valid {
			expires = min(expires, deadline.Int64)
		}
		s.issued.remember(issuedKey{session: session, ref: ref}, expires)
	}
}

func (s *Store) ArchiveRefWasIssued(session, ref string) bool {
	return s.issued.live(issuedKey{session: session, ref: ref})
}

func (s *Store) rememberOffers(session string, offers []FoldOffer, now time.Time, ttl time.Duration) {
	if len(offers) == 0 {
		return
	}
	if ttl == 0 {
		ttl = foldGrantTTL
	}
	expires := now.Add(min(ttl, foldGrantTTL)).UnixMicro()
	s.issued.mu.Lock()
	defer s.issued.mu.Unlock()
	for _, offer := range offers {
		s.issued.remember(issuedKey{session: session, ref: offer.ID, offer: true}, expires)
	}
}
