package promptstats

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

const Filename = "prompt-metrics.sqlite"

const Resource = "promptstats"

// Snapshot records estimated prompt composition and any provider-reported usage.
type Snapshot struct {
	Capture                  *Capture            `json:"-"`
	SentContext              []byte              `json:"-"`
	Reasoning                *ReasoningStats     `json:"reasoning,omitempty"`
	At                       time.Time           `json:"at"`
	Model                    string              `json:"model"`
	RequestKind              string              `json:"requestKind,omitempty"`
	Window                   int                 `json:"window"`
	InputTokens              int                 `json:"inputTokens"`
	SentTokens               int                 `json:"sentTokens"`
	SavedTokens              int                 `json:"savedTokens"`
	FoldTokens               int                 `json:"foldTokens"`
	PointerTokens            int                 `json:"pointerTokens"`
	Parts                    map[string]int      `json:"parts"`
	ProviderInputTokens      *int64              `json:"providerInputTokens,omitempty"`
	ProviderCachedTokens     *int64              `json:"providerCachedTokens,omitempty"`
	SavingsAttribution       *SavingsAttribution `json:"savingsAttribution,omitempty"`
	SavingsAttributionTotals *SavingsAttribution `json:"savingsAttributionTotals,omitempty"`
}

type Store struct {
	db *sql.DB
}

const schema = `CREATE TABLE IF NOT EXISTS prompt_metrics (
	storage_group TEXT NOT NULL,
	session TEXT NOT NULL,
	first_at INTEGER NOT NULL,
	latest_at INTEGER NOT NULL,
	requests INTEGER NOT NULL,
	total_saved_tokens INTEGER NOT NULL,
	snapshot BLOB NOT NULL,
	PRIMARY KEY (storage_group, session)
) WITHOUT ROWID;` + ompHandoffSchema + savingsSchema + ompSideSchema + stepsSchema + replaySchema

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("prompt metrics database path is empty")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("prompt metrics database path is not a regular file: %s", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// SQLite derives the permissions of WAL and shared-memory files from this file.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	// The driver runs COMMIT without a context. Keep SQLite's lock wait short
	// and let write enforce the longer retry budget when acquiring a writer.
	uri := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: "mode=rw&_busy_timeout=100&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate",
	}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schema)
		return err
	}); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize prompt metrics database: %w", err), db.Close())
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// write retries only acquisition of the immediate transaction. Once acquired,
// execute the write and attempt commit once, even if commit returns an error.
func (s *Store) write(ctx context.Context, record func(context.Context, *sql.Tx) error) error {
	// Bound lock retries even for callers that pass a context without a deadline.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err == nil {
			defer tx.Rollback()
			if err := record(ctx, tx); err != nil {
				return err
			}
			return tx.Commit()
		}
		var sqliteErr sqlite3.Error
		if !errors.As(err, &sqliteErr) || (sqliteErr.Code != sqlite3.ErrBusy && sqliteErr.Code != sqlite3.ErrLocked) {
			return err
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Store) Record(ctx context.Context, group, session string, snapshot Snapshot, trace *Trace) error {
	return s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return recordPrompt(ctx, tx, group, session, snapshot, trace)
	})
}

func recordPrompt(ctx context.Context, tx *sql.Tx, group, session string, snapshot Snapshot, trace *Trace) error {
	if err := recordSavings(ctx, tx, group, session, &snapshot, trace); err != nil {
		return err
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	// A request that began earlier can finish last and change cumulative totals.
	// Preserve the newest sample while refreshing its cumulative field in that case.
	_, err = tx.ExecContext(ctx, `INSERT INTO prompt_metrics
		(storage_group, session, first_at, latest_at, requests, total_saved_tokens, snapshot)
		VALUES (?1, ?2, ?3, ?3, 1, ?4, ?5)
		ON CONFLICT (storage_group, session) DO UPDATE SET
			first_at = min(first_at, excluded.first_at),
			latest_at = max(latest_at, excluded.latest_at),
			requests = requests + 1,
			total_saved_tokens = total_saved_tokens + excluded.total_saved_tokens,
			snapshot = CASE WHEN excluded.latest_at > latest_at THEN excluded.snapshot
				WHEN ?6 THEN CAST(json_set(CAST(snapshot AS TEXT), '$.savingsAttributionTotals',
					json_extract(CAST(excluded.snapshot AS TEXT), '$.savingsAttributionTotals')) AS BLOB)
				ELSE snapshot END`,
		group, session, snapshot.At.UnixNano(), int64(snapshot.SavedTokens), body, snapshot.SavingsAttribution != nil)
	if err != nil {
		return err
	}
	if snapshot.Capture != nil && snapshot.Capture.ID != "" {
		if err := writeStep(ctx, tx, group, session, snapshot, body); err != nil {
			return err
		}
		if err := writeReplay(ctx, tx, group, session, snapshot); err != nil {
			return err
		}
	}
	return nil
}
