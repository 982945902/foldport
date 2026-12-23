// Package shared stores explicitly published history snapshots separately from
// private archives. Shared records never grant access to a source session.
package shared

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

var ErrUnavailable = errors.New("share or mount unavailable")

// RequestKey indexes a private, request-local digest. Never pass client keys
// into the plugin header map or through an upstream relay.
type RequestKey struct{}

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_foreign_keys=on&_busy_timeout=3000&_journal_mode=WAL&_secure_delete=on"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS shares(
 id TEXT PRIMARY KEY, scope TEXT NOT NULL, owner TEXT NOT NULL, title TEXT NOT NULL, summary TEXT NOT NULL,
 created INTEGER NOT NULL, boundary TEXT NOT NULL, first_id TEXT NOT NULL, last_id TEXT NOT NULL,
 entries INTEGER NOT NULL, body BLOB NOT NULL);
 CREATE INDEX IF NOT EXISTS by_space ON shares(scope);
 CREATE TABLE IF NOT EXISTS readers(share TEXT REFERENCES shares(id) ON DELETE CASCADE, reader TEXT, PRIMARY KEY(share,reader));
 CREATE TABLE IF NOT EXISTS mounts(id TEXT PRIMARY KEY, share TEXT, reader TEXT, expires INTEGER NOT NULL,
 UNIQUE(share,reader), FOREIGN KEY(share,reader) REFERENCES readers(share,reader) ON DELETE CASCADE);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}
func (s *Store) Close() error { return s.db.Close() }

func newID(prefix string) (string, error) {
	var b [16]byte
	_, err := rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:]), err
}

type Record struct {
	ID         string `json:"share_id"`
	Owner      string `json:"author"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	Created    int64  `json:"created_at"`
	Count      int    `json:"entries"`
	Authorized bool   `json:"can_mount"`
	Mount      string `json:"mount,omitempty"`
	Expires    int64  `json:"expires_at,omitempty"`
}

func (s *Store) Publish(ctx context.Context, scope, owner, title, summary string, readers []string, span Span) (Record, error) {
	id, err := newID("sh_")
	if err != nil {
		return Record{}, err
	}
	r := Record{ID: id, Owner: owner, Title: title, Summary: summary, Created: time.Now().UnixMilli(), Count: len(span.Entries), Authorized: len(span.Entries) > 0}
	body, err := json.Marshal(span.Entries)
	if err != nil {
		return Record{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO shares (id,scope,owner,title,summary,created,boundary,first_id,last_id,entries,body)
 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, scope, owner, title, summary, r.Created, span.Boundary, span.Start, span.End, r.Count, body); err != nil {
		return Record{}, err
	}
	if r.Count > 0 {
		for _, reader := range append(readers, owner) {
			if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO readers VALUES(?,?)`, id, reader); err != nil {
				return Record{}, err
			}
		}
	}
	return r, tx.Commit()
}

// Limit and cursor apply to matching records, newest first. No private body
// or original tool data is examined during discovery.
func (s *Store) List(ctx context.Context, scope, reader, query, before string, limit int) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id,s.owner,s.title,s.summary,s.created,s.entries,r.reader IS NOT NULL,coalesce(m.id,''),coalesce(m.expires,0)
 FROM shares s LEFT JOIN readers r ON s.id=r.share AND r.reader=?
 LEFT JOIN mounts m ON s.id=m.share AND r.reader=m.reader AND m.expires>?
 WHERE scope=? AND (?='' OR s.rowid < (SELECT rowid FROM shares WHERE id=? AND scope=?)) ORDER BY s.rowid DESC`, reader, time.Now().UnixMilli(), scope, before, before, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Record{}
	terms := strings.Fields(strings.ToLower(query))
	for rows.Next() {
		var r Record
		if err = rows.Scan(&r.ID, &r.Owner, &r.Title, &r.Summary, &r.Created, &r.Count, &r.Authorized, &r.Mount, &r.Expires); err != nil {
			return nil, err
		}
		if len(terms) > 0 {
			text := strings.ToLower(r.Title + "\n" + r.Summary)
			match := true
			for _, term := range terms {
				if !strings.Contains(text, term) {
					match = false
					break
				}
			}
			if !match {
				continue
			}
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

type Mount struct {
	ID      string `json:"mount"`
	Share   string `json:"share_id"`
	Expires int64  `json:"expires_at"`
}

func (s *Store) Mount(ctx context.Context, scope, reader, id string, ttl int) (Mount, error) {
	mid, err := newID("mt_")
	if err != nil {
		return Mount{}, err
	}
	m := Mount{mid, id, time.Now().Add(time.Duration(ttl) * time.Second).UnixMilli()}
	res, err := s.db.ExecContext(ctx, `INSERT INTO mounts(id,share,reader,expires) SELECT ?,s.id,r.reader,? FROM shares s JOIN readers r ON s.id=r.share WHERE s.scope=? AND s.id=? AND r.reader=? ON CONFLICT(share,reader) DO UPDATE SET id=excluded.id, expires=excluded.expires`, mid, m.Expires, scope, id, reader)
	if err != nil {
		return Mount{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Mount{}, ErrUnavailable
	}
	return m, nil
}
func (s *Store) Unmount(ctx context.Context, scope, reader, id string) error {
	return s.remove(ctx, `DELETE FROM mounts WHERE id=? AND reader=? AND share IN (SELECT id FROM shares WHERE scope=?)`, id, reader, scope)
}
func (s *Store) Revoke(ctx context.Context, scope, owner, id string) error {
	return s.remove(ctx, `DELETE FROM shares WHERE id=? AND owner=? AND scope=?`, id, owner, scope)
}
func (s *Store) remove(ctx context.Context, sql string, args ...any) error {
	res, err := s.db.ExecContext(ctx, sql, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUnavailable
	}
	return nil
}
func (s *Store) Read(ctx context.Context, scope, reader, mount string) (string, []byte, error) {
	var id string
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT s.id,s.body FROM shares s JOIN mounts m ON m.share=s.id WHERE m.id=? AND m.reader=? AND s.scope=? AND m.expires>?`, mount, reader, scope, time.Now().UnixMilli()).Scan(&id, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrUnavailable
	}
	return id, body, err
}
