package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"foldport/internal/storagecfg"

	_ "github.com/mattn/go-sqlite3"
)

type Entry struct {
	Ref  string `json:"ref"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

type Hit struct {
	Ref          string `json:"ref"`
	Kind         string `json:"kind"`
	Snippet      string `json:"snippet"`
	Source       string `json:"source,omitempty"`
	OriginalRef  string `json:"original_ref,omitempty"`
	ContextMatch bool   `json:"-"`
}

type Store struct {
	db     *sql.DB
	cancel context.CancelFunc
	done   chan struct{}
	issued issuedIDs
}

// Shared stores are opened at startup. Exclusive stores open on first use.
type Groups struct {
	stores    map[string]*Store
	stateDir  string
	options   map[string]storagecfg.SQLite
	mu        sync.Mutex
	exclusive map[string]*Store
}

var groupName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func OpenGroups(stateDir string, names []string, options map[string]storagecfg.SQLite) (*Groups, error) {
	if strings.TrimSpace(stateDir) == "" || len(names) == 0 {
		return nil, errors.New("archive requires a state directory and storage groups")
	}
	groups := &Groups{stores: make(map[string]*Store, len(names)), stateDir: stateDir, options: options, exclusive: make(map[string]*Store)}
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
			groups.stores[name], err = open(filepath.Join(dir, "archive.sqlite"), options[name])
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

func exclusiveArchivePath(state, session string) string {
	return filepath.Join(state, "exclusive", fmt.Sprintf("%x.sqlite", sha256.Sum256([]byte(session))))
}

// Exclusive opens an already provisioned private archive using its group's settings.
func (g *Groups) Exclusive(group, session string) (*Store, error) {
	if _, ok := g.Store(group); !ok || session == "" {
		return nil, errors.New("exclusive archive requires a storage group and a session")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if store := g.exclusive[session]; store != nil {
		return store, nil
	}
	path := exclusiveArchivePath(g.stateDir, session)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	store, err := open(path, g.options[group])
	if err == nil {
		g.exclusive[session] = store
	}
	return store, err
}

func (g *Groups) Close() error {
	var err error
	for _, s := range g.stores {
		if s != nil {
			err = errors.Join(err, s.Close())
		}
	}
	for _, s := range g.exclusive {
		err = errors.Join(err, s.Close())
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
	return open(path, storagecfg.SQLite{})
}

func open(path string, options storagecfg.SQLite) (*Store, error) {
	if err := options.Validate(); err != nil {
		return nil, err
	}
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
	synchronous := options.Synchronous
	if synchronous == "" {
		synchronous = "FULL"
	}
	query := url.Values{"_busy_timeout": {"5000"}, "_synchronous": {synchronous}, "_txlock": {"immediate"}}
	if options.CacheKiB != 0 {
		query.Set("_cache_size", strconv.Itoa(-options.CacheKiB))
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query.Encode()}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if err := initialize(db, synchronous); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize archive: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Store{db: db, cancel: cancel, done: make(chan struct{})}
	go s.reap(ctx)
	return s, nil
}

func initialize(db *sql.DB, synchronous string) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// A new database can still be in rollback-journal mode while installing
	// the schema. Use FULL until startup has verified WAL mode.
	if synchronous == "NORMAL" {
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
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
	if _, err := tx.Exec(jevSchema); err != nil {
		return err
	}
	if _, err := tx.Exec(foldSchema); err != nil {
		return err
	}
	if _, err := tx.Exec(summaryAuditSchema); err != nil {
		return err
	}
	if err := migrateFoldGrants(tx); err != nil {
		return err
	}
	if err := initializeSearch(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("SQLite selected journal mode %q", mode)
	}
	if synchronous == "NORMAL" {
		_, err := conn.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
		return err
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
		cutoff := time.Now().UnixMicro()
		for _, query := range [...]string{
			`DELETE FROM archive_entries WHERE id IN (SELECT id FROM archive_entries WHERE expires <= ? ORDER BY expires LIMIT ?)`,
			`DELETE FROM jev_views WHERE rowid IN (SELECT rowid FROM jev_views WHERE expires <= ? ORDER BY expires LIMIT ?)`,
			`DELETE FROM history_offers WHERE rowid IN (SELECT rowid FROM history_offers WHERE expires <= ? ORDER BY expires LIMIT ?)`,
			`DELETE FROM history_offer_notices WHERE rowid IN (SELECT rowid FROM history_offer_notices WHERE expires <= ? ORDER BY expires LIMIT ?)`,
			`UPDATE history_fold_grants SET body=NULL WHERE rowid IN (SELECT rowid FROM history_fold_grants WHERE body IS NOT NULL AND expires<=?1 AND source_expiry<=?1 ORDER BY expires LIMIT ?2)`,
			`DELETE FROM history_fold_grants WHERE rowid IN (SELECT rowid FROM history_fold_grants WHERE expires <= ? - ` + foldGrantDiagnosticMicros + ` ORDER BY expires LIMIT ?)`,
		} {
			res, err := s.db.ExecContext(ctx, query, cutoff, batch)
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("archive expiry cleanup: %v", err)
				}
				break
			}
			if n, _ := res.RowsAffected(); n == batch {
				delay = 100 * time.Millisecond
			}
		}
		timer.Reset(delay)
	}
}

type Original struct {
	Kind string
	Text string
}

func originalRef(ctx context.Context, h hash.Hash, buf []byte, session string, e Original) (string, error) {
	h.Reset()
	fmt.Fprintf(h, "%d:%s%d:%s", len(session), session, len(e.Kind), e.Kind)
	for text := e.Text; len(text) != 0; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n := copy(buf, text)
		h.Write(buf[:n])
		text = text[n:]
	}
	return "fp_" + base64.RawURLEncoding.EncodeToString(h.Sum(buf[:0])[:16]), ctx.Err()
}

// OriginalRefs returns a sequential, session-scoped reference calculator.
// A matching identity alone is not proof the original still exists.
func OriginalRefs(ctx context.Context, session string) func(Original) (string, error) {
	h := sha256.New()
	var buf [8192]byte
	return func(e Original) (string, error) { return originalRef(ctx, h, buf[:], session, e) }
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
	reference := OriginalRefs(ctx, session)
	for i, e := range entries {
		if strings.TrimSpace(e.Kind) == "" {
			return nil, errors.New("archive entry kind is empty")
		}
		ref, err := reference(e)
		if err != nil {
			return nil, err
		}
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
			// Retire the old lifetime and its view/search metadata before reusing the ref.
			if _, err := tx.ExecContext(ctx, `DELETE FROM archive_entries WHERE session=? AND ref=? AND expires<=?`, session, ref, cutoff); err != nil {
				return nil, err
			}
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

// Promote makes every live temporary entry for this session permanent. Most
// requests in a permanent archive can skip the write transaction entirely.
func (s *Store) Promote(ctx context.Context, session string) error {
	const live = `session = ? AND expires > ?`
	var pending bool
	cutoff := time.Now().UnixMicro()
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_entries WHERE `+live+`) OR EXISTS(SELECT 1 FROM jev_views WHERE `+live+`) OR EXISTS(SELECT 1 FROM history_offers WHERE `+live+`)`, session, cutoff, session, cutoff, session, cutoff).Scan(&pending); err != nil || !pending {
		return err
	}
	// Begin takes the write lock before sampling the cutoff so lock contention
	// cannot promote entries that expired while waiting for the writer.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoff = time.Now().UnixMicro()
	if _, err := tx.ExecContext(ctx, `UPDATE archive_entries SET expires = NULL WHERE `+live, session, cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jev_views SET expires = NULL WHERE `+live, session, cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE history_offers SET expires = NULL WHERE `+live, session, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}
