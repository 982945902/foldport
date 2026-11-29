package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type Entry struct {
	Ref  string `json:"ref"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

type Hit struct {
	Ref     string `json:"ref"`
	Kind    string `json:"kind"`
	Snippet string `json:"snippet"`
}

type Store struct {
	db     *sql.DB
	cancel context.CancelFunc
	done   chan struct{}
}

// Groups is immutable after opening. Each store owns its connections and expiry worker.
type Groups struct {
	stores map[string]*Store
}

var groupName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func OpenGroups(stateDir string, names []string) (*Groups, error) {
	if strings.TrimSpace(stateDir) == "" || len(names) == 0 {
		return nil, errors.New("archive requires a state directory and storage groups")
	}
	groups := &Groups{stores: make(map[string]*Store, len(names))}
	for _, name := range names {
		if _, exists := groups.stores[name]; exists || !groupName.MatchString(name) {
			return nil, fmt.Errorf("invalid or duplicate storage group %q", name)
		}
		groups.stores[name] = nil
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	root := filepath.Join(stateDir, "groups")
	if err := groupDir(root); err != nil {
		return nil, err
	}
	for _, name := range names {
		dir := filepath.Join(root, name)
		err := groupDir(dir)
		if err == nil {
			groups.stores[name], err = Open(filepath.Join(dir, "archive.sqlite"))
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("open archive group %q: %w", name, err), groups.Close())
		}
	}
	return groups, nil
}

// Reject existing symlinks so a configured group cannot alias a sibling directory.
func groupDir(path string) error {
	if err := os.Mkdir(path, 0700); !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		return fmt.Errorf("archive group path is not a directory: %s", path)
	}
	return err
}

func (g *Groups) Store(group string) (*Store, bool) {
	s, ok := g.stores[group]
	return s, ok
}

func (g *Groups) Close() error {
	var err error
	for _, s := range g.stores {
		if s != nil {
			err = errors.Join(err, s.Close())
		}
	}
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS archive_entries (
    id INTEGER PRIMARY KEY,
    session TEXT NOT NULL,
    ref TEXT NOT NULL,
    kind TEXT NOT NULL,
    body TEXT NOT NULL,
    expires INTEGER,
    UNIQUE (session, ref)
);
CREATE INDEX IF NOT EXISTS archive_recent ON archive_entries(session, id DESC);
CREATE INDEX IF NOT EXISTS archive_expiry ON archive_entries(expires) WHERE expires IS NOT NULL;
PRAGMA application_id = 0x46505431;`

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("archive path is empty")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("archive path is not a regular file: %s", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// SQLite derives the permissions of WAL and shared-memory files from this file.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "_busy_timeout=5000&_synchronous=FULL&_txlock=immediate"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if err := initialize(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize archive: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Store{db: db, cancel: cancel, done: make(chan struct{})}
	go s.reap(ctx)
	return s, nil
}

func initialize(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var appID int
	if err := tx.QueryRow("PRAGMA application_id").Scan(&appID); err != nil {
		return err
	}
	if appID == 0 {
		var objects int
		if err := tx.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'").Scan(&objects); err != nil {
			return err
		}
		if objects != 0 {
			return errors.New("existing SQLite database is not a Foldport archive")
		}
	} else if appID != 0x46505431 {
		return errors.New("SQLite application ID belongs to another database")
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("SQLite selected journal mode %q", mode)
	}
	return nil
}

func (s *Store) Close() error {
	s.cancel()
	<-s.done
	return s.db.Close()
}

func (s *Store) reap(ctx context.Context) {
	defer close(s.done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// Release the writer between batches even when reopening a large expired cache.
		const batch = 64
		delay := time.Minute
		res, err := s.db.ExecContext(ctx, `DELETE FROM archive_entries WHERE id IN (
			SELECT id FROM archive_entries WHERE expires <= ? ORDER BY expires LIMIT ?
		)`, time.Now().UnixMicro(), batch)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("archive expiry cleanup: %v", err)
			}
		} else if n, _ := res.RowsAffected(); n == batch {
			delay = 100 * time.Millisecond
		}
		timer.Reset(delay)
	}
}

type Original struct {
	Kind string
	Text string
}

// PutBatch preserves input order and commits the entire capture before publishing
// its refs. A live temporary deadline stays fixed on replay until promoted.
func (s *Store) PutBatch(ctx context.Context, session string, entries []Original, ttl time.Duration) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(session) == "" || ttl < 0 {
		return nil, errors.New("archive write requires a session and nonnegative TTL")
	}
	refs := make([]string, len(entries))
	if len(entries) == 0 {
		return refs, nil
	}
	bodies := make(map[string]int, len(entries))
	unique := make([]string, 0, len(entries))
	h := sha256.New()
	var buf [8192]byte
	for i, e := range entries {
		if strings.TrimSpace(e.Kind) == "" {
			return nil, errors.New("archive entry kind is empty")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h.Reset()
		fmt.Fprintf(h, "%d:%s%d:%s", len(session), session, len(e.Kind), e.Kind)
		for text := e.Text; len(text) != 0; {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n := copy(buf[:], text)
			h.Write(buf[:n])
			text = text[n:]
		}
		ref := "fp_" + base64.RawURLEncoding.EncodeToString(h.Sum(buf[:0])[:16])
		refs[i] = ref
		if _, found := bodies[ref]; !found {
			unique = append(unique, ref)
			bodies[ref] = i
		}
	}
	// A missing map entry means absent. A present SQL NULL means permanent.
	stored := make(map[string]sql.NullInt64, len(unique))
	for start := 0; start < len(unique); start += 256 {
		chunk := unique[start:min(start+256, len(unique))]
		if err := s.readDeadlines(ctx, session, chunk, stored); err != nil {
			return nil, err
		}
	}
	retained := func(ref string, now int64) bool {
		deadline, ok := stored[ref]
		return ok && (!deadline.Valid || (ttl > 0 && deadline.Int64 > now))
	}
	cutoff := time.Now().UnixMicro()
	if !slices.ContainsFunc(unique, func(ref string) bool { return !retained(ref, cutoff) }) {
		return refs, nil
	}
	// Immediate transaction. Re-evaluate expiry after acquiring the writer.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	cutoff = now.UnixMicro()
	var expires any
	if ttl > 0 {
		expires = now.Add(ttl).UnixMicro()
	}
	for _, ref := range unique {
		if retained(ref, cutoff) {
			continue
		}
		if deadline := stored[ref]; ttl == 0 && deadline.Valid && deadline.Int64 > cutoff {
			// Live rows cannot have been reaped. Promote without binding their bodies.
			_, err = tx.ExecContext(ctx, `UPDATE archive_entries SET expires=NULL WHERE session=? AND ref=? AND expires IS NOT NULL`, session, ref)
		} else {
			e := entries[bodies[ref]]
			_, err = tx.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body,expires) VALUES (?,?,?,?,?)
				ON CONFLICT(session,ref) DO UPDATE SET expires=excluded.expires
				WHERE archive_entries.expires IS NOT NULL AND (excluded.expires IS NULL OR archive_entries.expires <= ?)`,
				session, ref, e.Kind, e.Text, expires, cutoff)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return refs, nil
}

func (s *Store) readDeadlines(ctx context.Context, session string, refs []string, dst map[string]sql.NullInt64) error {
	args := make([]any, 1, len(refs)+1)
	args[0] = session
	for _, ref := range refs {
		args = append(args, ref)
	}
	q := `SELECT ref,expires FROM archive_entries WHERE session=? AND ref IN (?` + strings.Repeat(",?", len(refs)-1) + `)`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ref string
		var expires sql.NullInt64
		if err := rows.Scan(&ref, &expires); err != nil {
			return err
		}
		dst[ref] = expires
	}
	return rows.Err()
}

func (s *Store) Get(ctx context.Context, session, ref string) (Entry, error) {
	var e Entry
	err := s.db.QueryRowContext(ctx, `SELECT ref, kind, body FROM archive_entries
		WHERE session = ? AND ref = ? AND (expires IS NULL OR expires > ?)`, session, ref, time.Now().UnixMicro()).Scan(&e.Ref, &e.Kind, &e.Text)
	return e, err
}

// Search matches every whitespace-separated term literally anywhere in the body.
// SQLite folds ASCII case and counts UTF-8 characters for snippet boundaries.
func (s *Store) Search(ctx context.Context, session, query string, limit int) ([]Hit, error) {
	terms := strings.Fields(query)
	if len(terms) == 0 || len(terms) > 32 {
		return nil, errors.New("archive search requires 1 to 32 terms")
	}
	if limit <= 0 {
		limit = 10
	} else if limit > 100 {
		limit = 100
	}
	const match = "instr(lower(body), lower(?))"
	q := `SELECT ref, kind, substr(body, max(1, ` + match + ` - 48), 192) FROM archive_entries
		WHERE session = ? AND (expires IS NULL OR expires > ?)` + strings.Repeat(" AND "+match+" > 0", len(terms)) + " ORDER BY id DESC LIMIT ?"
	args := make([]any, 0, len(terms)+4)
	args = append(args, terms[0], session, time.Now().UnixMicro())
	for _, term := range terms {
		args = append(args, term)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := make([]Hit, 0)
	for rows.Next() {
		var hit Hit
		if err := rows.Scan(&hit.Ref, &hit.Kind, &hit.Snippet); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// Promote makes every live temporary entry for this session permanent. Most
// requests in a permanent archive can skip the write transaction entirely.
func (s *Store) Promote(ctx context.Context, session string) error {
	const live = `session = ? AND expires > ?`
	var pending bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_entries WHERE `+live+`)`, session, time.Now().UnixMicro()).Scan(&pending); err != nil || !pending {
		return err
	}
	// Begin takes the write lock before sampling the cutoff so lock contention
	// cannot promote entries that expired while waiting for the writer.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE archive_entries SET expires = NULL WHERE `+live, session, time.Now().UnixMicro()); err != nil {
		return err
	}
	return tx.Commit()
}
