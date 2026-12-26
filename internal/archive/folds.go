package archive

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"foldport/internal/native"
)

const foldSchema = `
CREATE TABLE IF NOT EXISTS history_offers (
    session TEXT NOT NULL, first INTEGER NOT NULL, past INTEGER NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, separator BLOB NOT NULL, body BLOB NOT NULL,
    expires INTEGER, PRIMARY KEY(session,first), UNIQUE(session,start_ref), UNIQUE(session,end_ref)
);
CREATE INDEX IF NOT EXISTS history_offer_expiry ON history_offers(expires) WHERE expires IS NOT NULL;
CREATE TABLE IF NOT EXISTS history_offer_notices (
    session TEXT NOT NULL, profile TEXT NOT NULL, body BLOB NOT NULL, expires INTEGER,
    PRIMARY KEY(session,profile)
);
CREATE INDEX IF NOT EXISTS history_offer_notice_expiry ON history_offer_notices(expires) WHERE expires IS NOT NULL;
CREATE TABLE IF NOT EXISTS history_summaries (
    session TEXT NOT NULL, ref TEXT NOT NULL, topic TEXT NOT NULL, summary TEXT NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL,
    PRIMARY KEY(session,start_ref,end_ref)
);
CREATE INDEX IF NOT EXISTS history_summary_original ON history_summaries(session,ref);
CREATE TABLE IF NOT EXISTS history_pending_folds (
    session TEXT NOT NULL, start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, submitted_at INTEGER NOT NULL,
    PRIMARY KEY(session,start_ref,end_ref)
);
CREATE TRIGGER IF NOT EXISTS history_summary_removed AFTER DELETE ON history_summaries BEGIN
    DELETE FROM history_pending_folds WHERE session=OLD.session AND start_ref=OLD.start_ref AND end_ref=OLD.end_ref;
END;
CREATE TRIGGER IF NOT EXISTS history_original_removed BEFORE DELETE ON archive_entries WHEN OLD.kind='history_block' BEGIN
    DELETE FROM history_summaries WHERE session=OLD.session AND ref=OLD.ref;
END;`

// A FoldOffer is an eligible group or an advertised run of contiguous groups.
// Its endpoint refs authenticate the wire prefix, including each endpoint.
// Separator contains the original comma and whitespace before a staged group.
type FoldOffer struct {
	ID               string // set on advertised runs for structured submission
	First, Past      int
	StartRef, EndRef string
	Separator, Body  []byte
	Weight           int // meaningful wire bytes, zero for protected or uneconomic groups
	SourceBytes      int // original item bytes, set on advertised structured ranges
}

type FoldView struct {
	First, Past         int
	Ref, Topic, Summary string
	OfferID             string
	SubmittedAt         time.Time // nonzero until the saved summary is applied
	Temporary           bool      // an index must never outlive its source
	startRef, endRef    string
	originalHash       []byte
}

// MatchesSummary accepts the stored text or the original audited submission.
func (v FoldView) MatchesSummary(summary string) bool {
	return v.Summary == summary || (FoldSubmission{Summary: summary}).matchesAudit(v.originalHash)
}

// Look up placements on the current transcript. Both endpoints must match,
// every intervening item must still be eligible, and the original must live.
// The running total detects gaps without expanding spans into individual rows.
func currentFolds(ctx context.Context, tx *sql.Tx, session string, now int64) ([]FoldView, error) {
	rows, err := tx.QueryContext(ctx, `WITH units AS MATERIALIZED (
	    SELECT first,past,start_ref,end_ref,sum(past-first) OVER (ORDER BY first) AS covered
	    FROM history_offers WHERE session=?1 AND (expires IS NULL OR expires>?2)
	) SELECT a.first,b.past,s.ref,s.topic,s.summary,s.start_ref,s.end_ref,h.original_hash FROM history_summaries s
	JOIN units a ON a.start_ref=s.start_ref JOIN units b ON b.end_ref=s.end_ref
	JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref AND e.kind='history_block'
	LEFT JOIN history_summary_audits h ON h.session=s.session AND h.start_ref=s.start_ref AND h.end_ref=s.end_ref
	WHERE s.session=?1 AND (e.expires IS NULL OR e.expires>?2) AND a.first<=b.first
	AND b.covered-a.covered=b.past-a.past ORDER BY a.first,b.past DESC`, session, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var views []FoldView
	for rows.Next() {
		var v FoldView
		var start, end string
		if err := rows.Scan(&v.First, &v.Past, &v.Ref, &v.Topic, &v.Summary, &start, &end, &v.originalHash); err != nil {
			return nil, err
		}
		// A fork may make an older, longer placement eligible again.
		if len(views) == 0 || views[len(views)-1].Past <= v.First {
			v.OfferID = foldOfferID(session, start, end)
			views = append(views, v)
		}
	}
	return views, rows.Err()
}

// HasFoldHistory includes placements from another branch that can replay even
// when this request is too small to advertise any new ranges.
func (s *Store) HasFoldHistory(ctx context.Context, session string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_offers WHERE session=?1)
	    OR EXISTS(SELECT 1 FROM history_summaries WHERE session=?1)`, session).Scan(&exists)
	return exists, err
}

// MatchHistoryFolds projects committed summaries onto this request without staging originals.
func (s *Store) MatchHistoryFolds(ctx context.Context, session string, units []FoldOffer) ([]FoldView, error) {
	return matchSummaries(ctx, s.db, session, time.Now().UnixMicro(), units)
}

type foldReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Match authenticated endpoints without staging bodies. Legacy summaries can cover now-protected tools.
func matchSummaries(ctx context.Context, db foldReader, session string, now int64, units []FoldOffer) ([]FoldView, error) {
	if len(units) == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT s.start_ref,s.end_ref,s.ref,s.topic,s.summary,p.submitted_at,e.expires IS NOT NULL,h.original_hash
	    FROM history_summaries s JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref
	    LEFT JOIN history_pending_folds p ON p.session=s.session AND p.start_ref=s.start_ref AND p.end_ref=s.end_ref
	    LEFT JOIN history_summary_audits h ON h.session=s.session AND h.start_ref=s.start_ref AND h.end_ref=s.end_ref
	    WHERE s.session=? AND e.kind='history_block' AND (e.expires IS NULL OR e.expires>?)`, session, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var starts, ends map[string]int
	var views []FoldView
	for rows.Next() {
		var start, end string
		var v FoldView
		var submitted sql.NullInt64
		if err := rows.Scan(&start, &end, &v.Ref, &v.Topic, &v.Summary, &submitted, &v.Temporary, &v.originalHash); err != nil {
			return nil, err
		}
		if starts == nil {
			starts, ends = make(map[string]int, len(units)), make(map[string]int, len(units))
			for i, u := range units {
				starts[u.StartRef], ends[u.EndRef] = i, i
			}
		}
		lo, left := starts[start]
		hi, right := ends[end]
		if !left || !right || hi < lo {
			continue
		}
		v.First, v.Past = units[lo].First, units[hi].Past
		for lo < hi && units[lo].Past == units[lo+1].First {
			lo++
		}
		if lo == hi {
			v.OfferID = foldOfferID(session, start, end)
			if submitted.Valid {
				v.SubmittedAt = time.UnixMicro(submitted.Int64)
				v.startRef, v.endRef = start, end
			}
			views = append(views, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(views, func(a, b FoldView) int {
		if a.First == b.First {
			return cmp.Compare(b.Past, a.Past)
		}
		return cmp.Compare(a.First, b.First)
	})
	live := views[:0]
	for _, v := range views {
		if len(live) == 0 || live[len(live)-1].Past <= v.First {
			live = append(live, v)
		}
	}
	return live, nil
}

type retainedOffer struct {
	start, end string
	expires    sql.NullInt64
	placement  bool // empty body stands for an already-archived summary
}

// The live advertisements are a durable per-group frontier. Both refs bind
// the exact transcript prefix. The writer lock covers matching, gate accounting,
// and publication so parallel retries can advertise a new batch only once.
// gate == 0 preserves the legacy all-eligible-groups cadence.
func (s *Store) SyncFoldOffers(ctx context.Context, session string, ttl time.Duration, units []FoldOffer, advertise bool, gate int) ([]FoldView, []FoldOffer, error) {
	return s.syncFoldOffers(ctx, session, ttl, units, advertise, gate, -1, nil, FoldOfferTrace{})
}

// SyncFoldOfferIDs publishes durable grants for advertised ranges at eligible group boundaries.
func (s *Store) SyncFoldOfferIDs(ctx context.Context, session string, ttl time.Duration, units []FoldOffer, advertise bool, gate, minSourceBytes int, proof FoldOfferProof, trace FoldOfferTrace) ([]FoldView, []FoldOffer, error) {
	return s.syncFoldOffers(ctx, session, ttl, units, advertise, gate, max(0, minSourceBytes), proof, trace)
}

func (s *Store) syncFoldOffers(ctx context.Context, session string, ttl time.Duration, units []FoldOffer, advertise bool, gate, minSourceBytes int, proof FoldOfferProof, trace FoldOfferTrace) ([]FoldView, []FoldOffer, error) {
	offerIDs := minSourceBytes >= 0
	if strings.TrimSpace(session) == "" || ttl < 0 || gate < 0 {
		return nil, nil, errors.New("fold projection requires a session and nonnegative TTL and gate")
	}
	if len(units) == 0 {
		if err := s.CheckFoldOfferBranch(ctx, session, proof); err != nil {
			return nil, nil, err
		}
		var active bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_offers WHERE session=?)`, session).Scan(&active); err != nil || !active {
			return nil, nil, err
		}
		_, err := s.db.ExecContext(ctx, `DELETE FROM history_offers WHERE session=?`, session)
		return nil, nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	if err := checkFoldOfferBranch(ctx, tx, session, proof, now.UnixMicro()); err != nil {
		return nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT first,start_ref,end_ref,expires,length(body)=0 FROM history_offers WHERE session=?`, session)
	if err != nil {
		return nil, nil, err
	}
	old := make(map[int]retainedOffer)
	for rows.Next() {
		var i int
		var v retainedOffer
		if err := rows.Scan(&i, &v.start, &v.end, &v.expires, &v.placement); err != nil {
			rows.Close()
			return nil, nil, err
		}
		old[i] = v
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var views []FoldView
	if gate > 0 {
		views, err = matchSummaries(ctx, tx, session, now.UnixMicro(), units)
		if err != nil {
			return nil, nil, err
		}
	}
	matches := func(o FoldOffer) bool {
		v, ok := old[o.First]
		return ok && v.start == o.StartRef && v.end == o.EndRef && v.placement == (len(o.Body) == 0) && (!v.expires.Valid || v.expires.Int64 > now.UnixMicro())
	}
	var insert, hints []FoldOffer
	var promote []int
	keep := func(o FoldOffer) {
		if matches(o) {
			if ttl == 0 && old[o.First].expires.Valid {
				promote = append(promote, o.First)
			}
			delete(old, o.First)
		} else {
			insert = append(insert, o)
		}
	}
	view, weight := 0, 0
	for i := 0; i < len(units); i++ {
		o := units[i]
		if view < len(views) && o.First == views[view].First {
			v := views[view]
			for units[i].Past < v.Past {
				i++
			}
			// A commit retry needs just its endpoints. Reuse the archived
			// original through the live summary, including on branch return.
			o.Past, o.EndRef = v.Past, units[i].EndRef
			o.Body, o.Separator = []byte{}, []byte{}
			keep(o)
			view++
			continue
		}
		switch {
		case gate == 0:
			keep(o)
		case o.Weight == 0:
		case matches(o):
			keep(o)
		case advertise:
			weight += o.Weight
			hints = append(hints, o)
		}
	}
	if gate > 0 {
		if weight >= gate {
			for _, o := range hints {
				keep(o)
			}
		} else {
			hints = nil
		}
	}
	for i := range old {
		if _, err := tx.ExecContext(ctx, `DELETE FROM history_offers WHERE session=? AND first=?`, session, i); err != nil {
			return nil, nil, err
		}
	}
	for _, i := range promote {
		if _, err := tx.ExecContext(ctx, `UPDATE history_offers SET expires=NULL WHERE session=? AND first=?`, session, i); err != nil {
			return nil, nil, err
		}
	}
	var expires any
	if ttl > 0 {
		expires = now.Add(ttl).UnixMicro()
	}
	for _, o := range insert {
		if _, err := tx.ExecContext(ctx, `INSERT INTO history_offers(session,first,past,start_ref,end_ref,separator,body,expires) VALUES (?,?,?,?,?,?,?,?)`,
			session, o.First, o.Past, o.StartRef, o.EndRef, o.Separator, o.Body, expires); err != nil {
			return nil, nil, err
		}
	}
	if gate == 0 || len(views) != 0 {
		// Resolve default placements and check the selected originals' final
		// lifetimes after any large writes, just before publishing the turn.
		views, err = currentFolds(ctx, tx, session, time.Now().UnixMicro())
		if err != nil {
			return nil, nil, err
		}
	}
	if gate == 0 {
		j := 0
		if !offerIDs {
			hints = units[:0]
		}
		for _, o := range units {
			for j < len(views) && views[j].Past <= o.First {
				j++
			}
			if j == len(views) || o.First < views[j].First {
				hints = append(hints, o)
			}
		}
	}
	if offerIDs && !advertise {
		hints = nil
	}
	if offerIDs && advertise {
		hints, err = publishFoldOfferIDs(ctx, tx, session, hints, minSourceBytes, now, ttl, trace)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	if offerIDs {
		s.rememberOffers(session, hints, now, ttl)
		trace.issued(ctx, session, hints)
	}
	return views, hints, nil
}

type FoldSubmission struct {
	StartRef, EndRef string
	Topic, Summary   string
	MessageBytes     int  // size of the complete rendered replacement, including its archive ref
	DeferApply       bool // keep the committed original and receipt available before replacing history
	auditOriginal    [32]byte
}

// ApplySubmittedFolds clears the pending markers for placements proven by this
// request and returns the number cleared. Another request can have already
// applied the same placements since the projection read its views.
func (s *Store) ApplySubmittedFolds(ctx context.Context, session string, views []FoldView) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	count := 0
	for _, v := range views {
		if !v.SubmittedAt.IsZero() {
			result, err := tx.ExecContext(ctx, `DELETE FROM history_pending_folds WHERE session=? AND start_ref=? AND end_ref=? AND submitted_at=?`,
				session, v.startRef, v.endRef, v.SubmittedAt.UnixMicro())
			if err != nil {
				return 0, err
			}
			if n, err := result.RowsAffected(); err == nil {
				count += int(n)
			}
		}
	}
	return count, tx.Commit()
}

type foldSelection struct {
	FoldSubmission
	first, past, ordinal int
}

var errStaleFold = errors.New("fold range is stale, protected, or outside this session's current eligible ranges")

// CommitHistoryFolds resolves all references against one live offer snapshot
// under SQLite's immediate writer lock. Concurrent receipts cannot overwrite
// a summary or commit overlapping ranges. Exact repeats return the same refs.
func (s *Store) CommitHistoryFolds(ctx context.Context, session string, ttl time.Duration, batch []FoldSubmission) ([]string, error) {
	return s.commitHistoryFolds(ctx, session, ttl, batch)
}

func (s *Store) commitHistoryFolds(ctx context.Context, session string, ttl time.Duration, batch []FoldSubmission) ([]string, error) {
	if strings.TrimSpace(session) == "" || ttl < 0 || len(batch) == 0 {
		return nil, errors.New("fold submission requires ranges, a session and nonnegative TTL")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	views, err := currentFolds(ctx, tx, session, now.UnixMicro())
	if err != nil {
		return nil, err
	}
	selections := make([]foldSelection, len(batch))
	for i, f := range batch {
		v := foldSelection{FoldSubmission: f, ordinal: i}
		err := tx.QueryRowContext(ctx, `SELECT a.first,b.past FROM history_offers a JOIN history_offers b ON a.session=b.session
		    WHERE a.session=? AND a.start_ref=? AND b.end_ref=? AND a.first<=b.first`, session, f.StartRef, f.EndRef).Scan(&v.first, &v.past)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s–%s; wait for a fresh history offer", errStaleFold, f.StartRef, f.EndRef)
		}
		if err != nil {
			return nil, err
		}
		selections[i] = v
	}
	slices.SortFunc(selections, func(a, b foldSelection) int { return cmp.Compare(a.first, b.first) })
	refs := make([]string, len(batch))
	var earliest int64 // recheck retention after processing the entire batch
	var scratch [8192]byte
	h := sha256.New()
	j := 0
	immediate := 0
	for i, f := range selections {
		if i > 0 && selections[i-1].past > f.first {
			return nil, errors.New("submitted fold ranges overlap")
		}
		for j < len(views) && views[j].Past <= f.first {
			j++
		}
		if j < len(views) && views[j].First < f.past {
			v := views[j]
			if v.First != f.first || v.Past != f.past || v.Topic != f.Topic ||
				(v.Summary != f.Summary && !f.matchesAudit(v.originalHash)) {
				return nil, errors.New("fold range overlaps an existing summary")
			}
			// The same live placement is already committed. A retry needs
			// only retention metadata, never its potentially large original.
			var lifetime sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT min(expires) FROM (
			    SELECT expires FROM history_offers WHERE session=?1 AND first>=?2 AND first<?3
			    UNION ALL SELECT expires FROM archive_entries WHERE session=?1 AND ref=?4)`, session, f.first, f.past, v.Ref).Scan(&lifetime)
			if err != nil {
				return nil, err
			}
			if lifetime.Valid && (earliest == 0 || lifetime.Int64 < earliest) {
				earliest = lifetime.Int64
			}
			if ttl == 0 && lifetime.Valid {
				if _, err := tx.ExecContext(ctx, `UPDATE archive_entries SET expires=NULL WHERE session=? AND ref=? AND expires IS NOT NULL`, session, v.Ref); err != nil {
					return nil, err
				}
			}
			refs[f.ordinal] = v.Ref
			continue
		}
		body, deadline, err := foldOriginal(ctx, tx, session, f, now.UnixMicro())
		if err != nil {
			if errors.Is(err, errStaleFold) {
				return nil, fmt.Errorf("%w in %s–%s", err, f.StartRef, f.EndRef)
			}
			return nil, err
		}
		if deadline.Valid && (earliest == 0 || deadline.Int64 < earliest) {
			earliest = deadline.Int64
		}
		ref, retained, err := saveFold(ctx, tx, session, ttl, now, f.FoldSubmission, body, deadline, h, scratch[:])
		if err != nil {
			return nil, err
		}
		if retained.Valid && (earliest == 0 || retained.Int64 < earliest) {
			earliest = retained.Int64
		}
		if err := coverFoldGrants(ctx, tx, session, f.first, f.past, f.StartRef, f.EndRef); err != nil {
			return nil, err
		}
		if !f.DeferApply {
			immediate++
		}
		refs[f.ordinal] = ref
	}
	if earliest != 0 && earliest <= time.Now().UnixMicro() {
		return nil, errStaleFold
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	native.Applied(ctx, immediate, "immediate")
	return refs, nil
}

func foldOriginal(ctx context.Context, tx *sql.Tx, session string, f foldSelection, now int64) (string, sql.NullInt64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT first,past,separator,body,expires FROM history_offers
	    WHERE session=? AND first>=? AND first<? AND (expires IS NULL OR expires>?) ORDER BY first`, session, f.first, f.past, now)
	var deadline sql.NullInt64
	if err != nil {
		return "", deadline, err
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteByte('[')
	next := f.first
	for rows.Next() {
		var first, past int
		var sep, raw sql.RawBytes
		var expires sql.NullInt64
		if err := rows.Scan(&first, &past, &sep, &raw, &expires); err != nil {
			return "", deadline, err
		}
		if first > next {
			return "", deadline, fmt.Errorf("%w: crosses an ineligible item at input position %d; use both endpoints from one offered line for each summary", errStaleFold, next+1)
		}
		if first != next || past > f.past || len(raw) == 0 {
			return "", deadline, errStaleFold
		}
		if first != f.first {
			b.Write(sep)
		}
		b.Write(raw)
		next = past
		if expires.Valid && (!deadline.Valid || expires.Int64 < deadline.Int64) {
			deadline = expires
		}
	}
	if err := rows.Err(); err != nil {
		return "", deadline, err
	}
	if next != f.past {
		return "", deadline, fmt.Errorf("%w: incomplete span", errStaleFold)
	}
	b.WriteByte(']')
	return b.String(), deadline, nil
}
