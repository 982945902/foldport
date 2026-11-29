package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// JevView pins the first model view of a host call. An empty Ref means FULL,
// regardless of Proof. For a stored view the caller supplies the proof of the
// exact wire result and the content-addressed ref returned by PutBatch.
type JevView struct {
	CallID string
	Proof  string
	Ref    string
}

const jevSchema = `
CREATE TABLE IF NOT EXISTS jev_views (
    session TEXT NOT NULL,
    call_id TEXT NOT NULL,
    proof TEXT NOT NULL,
    ref TEXT NOT NULL,
    expires INTEGER,
    PRIMARY KEY (session, call_id)
);
CREATE INDEX IF NOT EXISTS jev_expiry ON jev_views(expires) WHERE expires IS NOT NULL;
CREATE INDEX IF NOT EXISTS jev_original ON jev_views(session, ref) WHERE ref <> '';
CREATE TABLE IF NOT EXISTS jev_search_originals (
    session TEXT NOT NULL, ref TEXT NOT NULL, title TEXT NOT NULL,
    PRIMARY KEY(session,ref)
);
INSERT OR IGNORE INTO jev_search_originals(session,ref,title)
    SELECT DISTINCT v.session,v.ref,'tool' FROM jev_views v
    JOIN archive_entries e ON e.session=v.session AND e.ref=v.ref WHERE v.ref<>'';
CREATE TRIGGER IF NOT EXISTS jev_search_original_removed BEFORE DELETE ON archive_entries BEGIN
    DELETE FROM jev_search_originals WHERE session=OLD.session AND ref=OLD.ref;
END;
CREATE TRIGGER IF NOT EXISTS jev_original_removed BEFORE DELETE ON archive_entries BEGIN
    UPDATE jev_views SET ref='', proof='' WHERE session=OLD.session AND ref=OLD.ref AND ref<>'';
END;`

// All requested IDs share one SQLite snapshot even for histories larger than
// SQLite's bind-variable limit. The join never loads the original's body.
const jevIDs = `SELECT value FROM json_each(?)`

// The bool reports whether a commit must persist a dangling-ref demotion or
// promote a temporary decision. Plain reads never acquire the writer lock.
func (s *Store) readJevViews(ctx context.Context, session, ids string, promote bool) (map[string]JevView, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT v.call_id, v.proof, v.ref, v.expires, e.ref IS NOT NULL, e.expires
		FROM jev_views v LEFT JOIN archive_entries e ON e.session=v.session AND e.ref=v.ref
		WHERE v.session=? AND v.call_id IN (`+jevIDs+`)`, session, ids)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make(map[string]JevView)
	var needsWrite bool
	for rows.Next() {
		var v JevView
		var original bool
		var expires, originalExpires sql.NullInt64
		if err := rows.Scan(&v.CallID, &v.Proof, &v.Ref, &expires, &original, &originalExpires); err != nil {
			return nil, false, err
		}
		if expires.Valid || originalExpires.Valid {
			now := time.Now().UnixMicro()
			if expires.Valid && expires.Int64 <= now {
				continue
			}
			if originalExpires.Valid && originalExpires.Int64 <= now {
				original = false
			}
		}
		if !original {
			needsWrite = needsWrite || v.Ref != ""
			v.Ref, v.Proof = "", ""
		}
		out[v.CallID] = v
		needsWrite = needsWrite || (promote && expires.Valid)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, needsWrite, nil
}

// JevViews omits expired decisions. A live decision whose original is gone
// is returned as FULL, not as an invitation to judge an old call again.
func (s *Store) JevViews(ctx context.Context, session string, callIDs []string) (map[string]JevView, error) {
	if len(callIDs) == 0 {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(session) == "" {
		return nil, errors.New("Jev views require a session")
	}
	ids, err := json.Marshal(callIDs)
	if err != nil {
		return nil, err
	}
	out, _, err := s.readJevViews(ctx, session, string(ids), false)
	return out, err
}

// CommitJevViews merges first views atomically. A live FULL is absorbing;
// disagreement about either proof or ref, even within a batch, becomes FULL.
// Temporary retention stays fixed on replay; a zero TTL promotes a live row.
func (s *Store) CommitJevViews(ctx context.Context, session string, ttl time.Duration, want []JevView, titles map[string]string) (map[string]JevView, error) {
	if len(want) == 0 {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(session) == "" || ttl < 0 {
		return nil, errors.New("Jev commit requires a session and nonnegative TTL")
	}
	proposed := make(map[string]JevView, len(want))
	ids := make([]string, 0, len(want))
	for _, v := range want {
		if v.CallID == "" {
			return nil, errors.New("Jev view requires a call ID")
		}
		old, seen := proposed[v.CallID]
		if !seen {
			ids = append(ids, v.CallID)
		}
		if v.Ref == "" || v.Proof == "" || (seen && old != v) {
			v.Ref, v.Proof = "", ""
		}
		proposed[v.CallID] = v
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	keySet := string(encoded)
	current, needsWrite, err := s.readJevViews(ctx, session, keySet, ttl == 0)
	if err != nil {
		return nil, err
	}
	if len(current) == len(ids) && !needsWrite {
		unchanged := true
		for id, landed := range current {
			if landed.Ref != "" && landed != proposed[id] {
				unchanged = false
				break
			}
		}
		if unchanged {
			return current, nil
		}
	}
	// The fast-path snapshot may be stale. Under the immediate writer lock
	// first retire expired views, then merge against the actual live rows.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	cutoff := now.UnixMicro()
	var expires any
	if ttl > 0 {
		expires = now.Add(ttl).UnixMicro()
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jev_views WHERE session=? AND call_id IN (`+jevIDs+`) AND expires<=?`, session, keySet, cutoff); err != nil {
		return nil, err
	}
	upsert, err := tx.PrepareContext(ctx, `INSERT INTO jev_views(session,call_id,proof,ref,expires)
		VALUES (?1,?2,?3,COALESCE((SELECT ref FROM archive_entries WHERE session=?1 AND ref=?4
		AND (expires IS NULL OR expires>?6)),''),?5)
		ON CONFLICT(session,call_id) DO UPDATE SET
		ref=CASE WHEN jev_views.proof=excluded.proof AND jev_views.ref=excluded.ref THEN excluded.ref ELSE '' END,
		expires=CASE WHEN excluded.expires IS NULL THEN NULL ELSE jev_views.expires END
		WHERE (jev_views.ref<>'' AND (jev_views.proof<>excluded.proof OR jev_views.ref<>excluded.ref))
		OR (jev_views.expires IS NOT NULL AND excluded.expires IS NULL)`)
	if err != nil {
		return nil, err
	}
	defer upsert.Close()
	for _, v := range proposed {
		if _, err := upsert.ExecContext(ctx, session, v.CallID, v.Proof, v.Ref, expires, cutoff); err != nil {
			return nil, err
		}
		if title, ok := titles[v.CallID]; ok && v.Ref != "" {
			// Keep the searchable original even if a later replay must show FULL.
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO jev_search_originals(session,ref,title)
				SELECT session,ref,? FROM jev_views WHERE session=? AND call_id=? AND ref=? AND proof=?`,
				title, session, v.CallID, v.Ref, v.Proof)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	landed, _, err := s.readJevViews(ctx, session, keySet, false)
	if err != nil {
		return nil, err
	}
	for id, v := range landed {
		if v.Ref != "" && v != proposed[id] {
			landed[id] = JevView{CallID: id}
		}
	}
	return landed, nil
}
