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
)

const foldSchema = `
CREATE TABLE IF NOT EXISTS history_offers (
    session TEXT NOT NULL, first INTEGER NOT NULL, past INTEGER NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL, separator BLOB NOT NULL, body BLOB NOT NULL,
    expires INTEGER, PRIMARY KEY(session,first), UNIQUE(session,start_ref), UNIQUE(session,end_ref)
);
CREATE INDEX IF NOT EXISTS history_offer_expiry ON history_offers(expires) WHERE expires IS NOT NULL;
CREATE TABLE IF NOT EXISTS history_summaries (
    session TEXT NOT NULL, ref TEXT NOT NULL, topic TEXT NOT NULL, summary TEXT NOT NULL,
    start_ref TEXT NOT NULL, end_ref TEXT NOT NULL,
    PRIMARY KEY(session,start_ref,end_ref)
);
CREATE INDEX IF NOT EXISTS history_summary_original ON history_summaries(session,ref);
CREATE TRIGGER IF NOT EXISTS history_original_removed BEFORE DELETE ON archive_entries WHEN OLD.kind='history_block' BEGIN
    DELETE FROM history_summaries WHERE session=OLD.session AND ref=OLD.ref;
END;`

// A FoldOffer is one indivisible group of eligible items. Its endpoint refs
// authenticate the wire prefix, including the item at that endpoint. Separator
// contains the original comma and whitespace before the group.
type FoldOffer struct {
	First, Past      int
	StartRef, EndRef string
	Separator, Body  []byte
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

// SyncFoldOffers atomically replaces the current session's eligibility and
// resolves its already-authored spans. Replays retain deadlines and avoid
// binding or rewriting unchanged original bodies.
func (s *Store) SyncFoldOffers(ctx context.Context, session string, ttl time.Duration, offers []FoldOffer) ([]FoldView, error) {
	if strings.TrimSpace(session) == "" || ttl < 0 {
		return nil, errors.New("fold projection requires a session and nonnegative TTL")
	}
	if len(offers) == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_offers WHERE session=?)`, session).Scan(&exists); err != nil || !exists {
			return nil, err
		}
		_, err := s.db.ExecContext(ctx, `DELETE FROM history_offers WHERE session=?`, session)
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	rows, err := tx.QueryContext(ctx, `SELECT first,start_ref,end_ref,expires FROM history_offers WHERE session=? ORDER BY first`, session)
	if err != nil {
		return nil, err
	}
	type stored struct {
		start, end string
		expires    sql.NullInt64
	}
	old := make(map[int]stored)
	for rows.Next() {
		var i int
		var v stored
		if err := rows.Scan(&i, &v.start, &v.end, &v.expires); err != nil {
			rows.Close()
			return nil, err
		}
		old[i] = v
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var expires any
	if ttl > 0 {
		expires = now.Add(ttl).UnixMicro()
	}
	for _, o := range offers {
		v, found := old[o.First]
		delete(old, o.First)
		if found && v.start == o.StartRef && v.end == o.EndRef && (!v.expires.Valid || v.expires.Int64 > now.UnixMicro()) {
			if ttl == 0 && v.expires.Valid {
				_, err = tx.ExecContext(ctx, `UPDATE history_offers SET expires=NULL WHERE session=? AND first=?`, session, o.First)
			}
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO history_offers(session,first,past,start_ref,end_ref,separator,body,expires)
			    VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(session,first) DO UPDATE SET past=excluded.past,start_ref=excluded.start_ref,
			    end_ref=excluded.end_ref,separator=excluded.separator,body=excluded.body,expires=excluded.expires`,
				session, o.First, o.Past, o.StartRef, o.EndRef, o.Separator, o.Body, expires)
		}
		if err != nil {
			return nil, err
		}
	}
	for i := range old {
		if _, err := tx.ExecContext(ctx, `DELETE FROM history_offers WHERE session=? AND first=?`, session, i); err != nil {
			return nil, err
		}
	}
	views, err := currentFolds(ctx, tx, session, time.Now().UnixMicro())
	if err != nil {
		return nil, err
	}
	return views, tx.Commit()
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

// CommitHistoryFolds resolves all references against one live offer snapshot
// under SQLite's immediate writer lock. Concurrent receipts cannot overwrite
// a summary or commit overlapping ranges. Exact repeats return the same refs.
func (s *Store) CommitHistoryFolds(ctx context.Context, session string, ttl time.Duration, batch []FoldSubmission) ([]string, error) {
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
			return nil, errStaleFold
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
		if first != next || past > f.past {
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
