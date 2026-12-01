package archive

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const foldSchema = `
CREATE TABLE IF NOT EXISTS history_offers (
    session TEXT NOT NULL, first INTEGER NOT NULL, past INTEGER NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, separator BLOB NOT NULL, body BLOB NOT NULL,
    expires INTEGER, PRIMARY KEY(session,first), UNIQUE(session,start_ref), UNIQUE(session,end_ref)
);
CREATE INDEX IF NOT EXISTS history_offer_expiry ON history_offers(expires) WHERE expires IS NOT NULL;
CREATE TABLE IF NOT EXISTS history_offer_ids (
    session TEXT NOT NULL, id TEXT NOT NULL, first INTEGER NOT NULL, past INTEGER NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, PRIMARY KEY(session,id)
);
CREATE TRIGGER IF NOT EXISTS history_offer_removed AFTER DELETE ON history_offers BEGIN
    DELETE FROM history_offer_ids WHERE session=OLD.session AND first<=OLD.first AND past>OLD.first;
END;
CREATE TABLE IF NOT EXISTS history_summaries (
    session TEXT NOT NULL, ref TEXT NOT NULL, topic TEXT NOT NULL, summary TEXT NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL,
    PRIMARY KEY(session,start_ref,end_ref)
);
CREATE INDEX IF NOT EXISTS history_summary_original ON history_summaries(session,ref);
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
}

// Look up placements on the current transcript. Both endpoints must match,
// every intervening item must still be eligible, and the original must live.
// The running total detects gaps without expanding spans into individual rows.
func currentFolds(ctx context.Context, tx *sql.Tx, session string, now int64) ([]FoldView, error) {
	rows, err := tx.QueryContext(ctx, `WITH units AS MATERIALIZED (
	    SELECT first,past,start_ref,end_ref,sum(past-first) OVER (ORDER BY first) AS covered
	    FROM history_offers WHERE session=?1 AND (expires IS NULL OR expires>?2)
	) SELECT a.first,b.past,s.ref,s.topic,s.summary FROM history_summaries s
	JOIN units a ON a.start_ref=s.start_ref JOIN units b ON b.end_ref=s.end_ref
	JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref AND e.kind='history_block'
	WHERE s.session=?1 AND (e.expires IS NULL OR e.expires>?2) AND a.first<=b.first
	AND b.covered-a.covered=b.past-a.past ORDER BY a.first,b.past DESC`, session, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var views []FoldView
	for rows.Next() {
		var v FoldView
		if err := rows.Scan(&v.First, &v.Past, &v.Ref, &v.Topic, &v.Summary); err != nil {
			return nil, err
		}
		// A fork may make an older, longer placement eligible again.
		if len(views) == 0 || views[len(views)-1].Past <= v.First {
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
	rows, err := db.QueryContext(ctx, `SELECT s.start_ref,s.end_ref,s.ref,s.topic,s.summary
	    FROM history_summaries s JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref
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
		if err := rows.Scan(&start, &end, &v.Ref, &v.Topic, &v.Summary); err != nil {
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
	return s.syncFoldOffers(ctx, session, ttl, units, advertise, gate, -1)
}

// SyncFoldOfferIDs publishes IDs for advertised ranges at eligible group boundaries.
func (s *Store) SyncFoldOfferIDs(ctx context.Context, session string, ttl time.Duration, units []FoldOffer, advertise bool, gate, minSourceBytes int) ([]FoldView, []FoldOffer, error) {
	return s.syncFoldOffers(ctx, session, ttl, units, advertise, gate, max(0, minSourceBytes))
}

func (s *Store) syncFoldOffers(ctx context.Context, session string, ttl time.Duration, units []FoldOffer, advertise bool, gate, minSourceBytes int) ([]FoldView, []FoldOffer, error) {
	offerIDs := minSourceBytes >= 0
	if strings.TrimSpace(session) == "" || ttl < 0 || gate < 0 {
		return nil, nil, errors.New("fold projection requires a session and nonnegative TTL and gate")
	}
	if len(units) == 0 {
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM history_offer_ids WHERE session=?`, session); err != nil {
		return nil, nil, err
	}
	if offerIDs && !advertise {
		hints = nil
	}
	if offerIDs && advertise {
		hints, err = publishFoldOfferIDs(ctx, tx, session, hints, minSourceBytes)
		if err != nil {
			return nil, nil, err
		}
	}
	return views, hints, tx.Commit()
}

const maxFoldOfferBytes = 24 << 10

// MaxFoldOfferBatch is the maximum number of structured offers in one prompt and submission.
const MaxFoldOfferBatch = 64

func publishFoldOfferIDs(ctx context.Context, tx *sql.Tx, session string, hints []FoldOffer, minSourceBytes int) ([]FoldOffer, error) {
	if len(hints) == 0 {
		return nil, nil
	}
	offers := hints[:0]
	h := sha256.New()
	var scratch [sha256.Size]byte
	for i := 0; i < len(hints) && len(offers) < MaxFoldOfferBatch; {
		o := FoldOffer{First: hints[i].First, Past: hints[i].Past, StartRef: hints[i].StartRef, EndRef: hints[i].EndRef}
		bytes := len(hints[i].Body)
		i++
		for i < len(hints) && o.Past == hints[i].First {
			nextBytes := len(hints[i].Separator) + len(hints[i].Body)
			if nextBytes > maxFoldOfferBytes-bytes {
				break
			}
			bytes += nextBytes
			o.Past, o.EndRef = hints[i].Past, hints[i].EndRef
			i++
		}
		if bytes < minSourceBytes {
			continue
		}
		o.SourceBytes = bytes
		h.Reset()
		for _, part := range [...]string{session, o.StartRef, o.EndRef} {
			binary.BigEndian.PutUint64(scratch[:8], uint64(len(part)))
			h.Write(scratch[:8])
			h.Write([]byte(part))
		}
		o.ID = "o_" + base64.RawURLEncoding.EncodeToString(h.Sum(scratch[:0])[:8])
		if _, err := tx.ExecContext(ctx, `INSERT INTO history_offer_ids(session,id,first,past,start_ref,end_ref) VALUES (?,?,?,?,?,?)`,
			session, o.ID, o.First, o.Past, o.StartRef, o.EndRef); err != nil {
			return nil, err
		}
		offers = append(offers, o)
	}
	clear(hints[len(offers):])
	return offers, nil
}

type FoldSubmission struct {
	StartRef, EndRef string
	Topic, Summary   string
	MessageBytes     int // size of the complete rendered replacement, including its archive ref
}

type foldSelection struct {
	FoldSubmission
	first, past, ordinal int
}

var errStaleFold = errors.New("fold range is stale, protected, or outside this session's current eligible ranges")

// ErrInvalidOffer indicates a malformed structured offer ID.
var ErrInvalidOffer = errors.New("invalid history offer ID")

// ErrStaleOffer indicates that the session no longer grants the submitted span.
var ErrStaleOffer = errors.New("history offer is stale or unavailable; wait for a fresh history offer")

// CommitHistoryOffer resolves one structured offer against the session's live grants.
func (s *Store) CommitHistoryOffer(ctx context.Context, session string, ttl time.Duration, id string, submission FoldSubmission) (string, error) {
	var digest [8]byte
	if len(id) != 2+base64.RawURLEncoding.EncodedLen(len(digest)) || !strings.HasPrefix(id, "o_") {
		return "", ErrInvalidOffer
	}
	if n, err := base64.RawURLEncoding.Strict().Decode(digest[:], []byte(id[2:])); err != nil || n != len(digest) {
		return "", ErrInvalidOffer
	}
	refs, err := s.commitHistoryFolds(ctx, session, ttl, []FoldSubmission{submission}, id)
	if errors.Is(err, errStaleFold) {
		return "", ErrStaleOffer
	}
	if err != nil {
		return "", err
	}
	return refs[0], nil
}

// CommitHistoryFolds resolves all references against one live offer snapshot
// under SQLite's immediate writer lock. Concurrent receipts cannot overwrite
// a summary or commit overlapping ranges. Exact repeats return the same refs.
func (s *Store) CommitHistoryFolds(ctx context.Context, session string, ttl time.Duration, batch []FoldSubmission) ([]string, error) {
	return s.commitHistoryFolds(ctx, session, ttl, batch, "")
}

func (s *Store) commitHistoryFolds(ctx context.Context, session string, ttl time.Duration, batch []FoldSubmission, offerID string) ([]string, error) {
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
		var err error
		if offerID == "" {
			err = tx.QueryRowContext(ctx, `SELECT a.first,b.past FROM history_offers a JOIN history_offers b ON a.session=b.session
			    WHERE a.session=? AND a.start_ref=? AND b.end_ref=? AND a.first<=b.first`, session, f.StartRef, f.EndRef).Scan(&v.first, &v.past)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT first,past,start_ref,end_ref FROM history_offer_ids WHERE session=? AND id=?`,
				session, offerID).Scan(&v.first, &v.past, &v.StartRef, &v.EndRef)
		}
		if errors.Is(err, sql.ErrNoRows) {
			if offerID != "" {
				return nil, ErrStaleOffer
			}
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
	for i, f := range selections {
		if i > 0 && selections[i-1].past > f.first {
			return nil, errors.New("submitted fold ranges overlap")
		}
		for j < len(views) && views[j].Past <= f.first {
			j++
		}
		if j < len(views) && views[j].First < f.past {
			v := views[j]
			if v.First != f.first || v.Past != f.past || v.Topic != f.Topic || v.Summary != f.Summary {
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
		if f.MessageBytes >= len(body)-2 {
			return nil, errors.New("fold summary must be smaller than the selected original items")
		}
		if deadline.Valid && (earliest == 0 || deadline.Int64 < earliest) {
			earliest = deadline.Int64
		}
		if ttl > 0 {
			limit := now.Add(ttl).UnixMicro()
			if !deadline.Valid || limit < deadline.Int64 {
				deadline = sql.NullInt64{Int64: limit, Valid: true}
			}
		} else {
			deadline = sql.NullInt64{}
		}
		e := Original{Kind: "history_block", Text: body}
		ref, err := originalRef(ctx, h, scratch[:], session, e)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_entries WHERE session=? AND ref=? AND expires<=?`, session, ref, now.UnixMicro()); err != nil {
			return nil, err
		}
		var retained sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT expires FROM archive_entries WHERE session=? AND ref=? AND kind='history_block'`, session, ref).Scan(&retained)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body,expires) VALUES (?,?,?,?,?)`, session, ref, e.Kind, body, deadline)
			retained = deadline
		case err == nil && ttl == 0 && retained.Valid:
			_, err = tx.ExecContext(ctx, `UPDATE archive_entries SET expires=NULL WHERE session=? AND ref=?`, session, ref)
			retained = sql.NullInt64{}
		}
		if err != nil {
			return nil, err
		}
		if retained.Valid && (earliest == 0 || retained.Int64 < earliest) {
			earliest = retained.Int64
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO history_summaries(session,ref,topic,summary,start_ref,end_ref) VALUES (?,?,?,?,?,?)`, session, ref, f.Topic, f.Summary, f.StartRef, f.EndRef); err != nil {
			return nil, err
		}
		refs[f.ordinal] = ref
	}
	if earliest != 0 && earliest <= time.Now().UnixMicro() {
		return nil, errStaleFold
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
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
