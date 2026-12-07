package eval

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const evalSchema = `
CREATE TABLE IF NOT EXISTS eval_snapshots (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	generated_at TEXT NOT NULL,
	window TEXT NOT NULL,
	window_seconds INTEGER NOT NULL,
	health_score INTEGER NOT NULL,
	health_grade TEXT NOT NULL,
	cache_hit_rate REAL NOT NULL,
	bust_count INTEGER NOT NULL,
	main_spend_usd REAL NOT NULL,
	side_spend_usd REAL NOT NULL,
	net_roi_usd REAL NOT NULL,
	report_json BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS eval_snapshots_window_at ON eval_snapshots(window, generated_at DESC);

CREATE TABLE IF NOT EXISTS eval_cache_busts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	snapshot_id INTEGER NOT NULL,
	at TEXT NOT NULL,
	session TEXT NOT NULL,
	model TEXT NOT NULL,
	provider TEXT NOT NULL,
	cause TEXT NOT NULL,
	evidence TEXT NOT NULL,
	delta_tokens INTEGER NOT NULL,
	wasted_tokens INTEGER NOT NULL,
	wasted_usd REAL NOT NULL,
	hit_rate REAL NOT NULL,
	full_resend INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS eval_cache_busts_snapshot ON eval_cache_busts(snapshot_id);
CREATE INDEX IF NOT EXISTS eval_cache_busts_at ON eval_cache_busts(at DESC);

CREATE TABLE IF NOT EXISTS eval_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	created_at TEXT NOT NULL,
	kind TEXT NOT NULL,
	suite TEXT NOT NULL,
	commit_sha TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT '',
	passed INTEGER NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT '',
	details_json TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS eval_runs_created ON eval_runs(created_at DESC);
`

// Store persists L1 evaluation snapshots, attributed cache busts, and L2/L3 eval runs.
type Store struct {
	db *sql.DB
}

func DefaultStorePath(stateDir string) string {
	return filepath.Join(stateDir, "eval.sqlite")
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create eval store dir: %w", err)
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Set("_journal_mode", "WAL")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, fmt.Errorf("open eval store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(evalSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init eval schema: %w", err)
	}
	// Best-effort additive migration for existing eval.sqlite files created before status column existed.
	_, _ = db.Exec(`ALTER TABLE eval_runs ADD COLUMN status TEXT NOT NULL DEFAULT ''`)
	return &Store{db: db}, nil
}

func OpenStoreReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SaveSnapshot stores a full L1 report and its attributed cache busts atomically.
func (s *Store) SaveSnapshot(ctx context.Context, r *Report) (int64, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO eval_snapshots(
			generated_at, window, window_seconds,
			health_score, health_grade, cache_hit_rate, bust_count,
			main_spend_usd, side_spend_usd, net_roi_usd, report_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.GeneratedAt.UTC().Format(time.RFC3339Nano),
		r.Window, r.WindowSeconds,
		r.Health.Score, r.Health.Grade, r.Cache.HitRate, r.Cache.BustCount,
		r.ROI.Main.EstimatedUSD, r.ROI.Side.EstimatedUSD, r.ROI.NetROIUSD,
		raw,
	)
	if err != nil {
		return 0, err
	}
	snapID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}

	if len(r.Cache.Busts) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO eval_cache_busts(
				snapshot_id, at, session, model, provider, cause, evidence,
				delta_tokens, wasted_tokens, wasted_usd, hit_rate, full_resend
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for _, b := range r.Cache.Busts {
			full := 0
			if b.FullResend {
				full = 1
			}
			if _, err := stmt.ExecContext(ctx,
				snapID, b.At.UTC().Format(time.RFC3339Nano),
				b.Session, b.Model, b.Provider, b.Cause, b.Evidence,
				b.DeltaTokens, b.WastedTokens, b.WastedUSD, b.HitRate, full,
			); err != nil {
				return 0, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return snapID, nil
}

func (s *Store) LatestSnapshot(ctx context.Context, window string) (*Report, error) {
	var raw []byte
	var err error
	if window != "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT report_json FROM eval_snapshots WHERE window = ? ORDER BY generated_at DESC LIMIT 1`,
			window,
		).Scan(&raw)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT report_json FROM eval_snapshots ORDER BY generated_at DESC LIMIT 1`,
		).Scan(&raw)
	}
	if err != nil {
		return nil, err
	}
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) ListSnapshots(ctx context.Context, limit int) ([]SnapshotSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, generated_at, window, health_score, health_grade,
		       cache_hit_rate, bust_count, main_spend_usd, side_spend_usd, net_roi_usd
		FROM eval_snapshots
		ORDER BY generated_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SnapshotSummary{}
	for rows.Next() {
		var item SnapshotSummary
		var atRaw string
		if err := rows.Scan(
			&item.ID, &atRaw, &item.Window, &item.HealthScore, &item.HealthGrade,
			&item.CacheHitRate, &item.BustCount, &item.MainSpendUSD, &item.SideSpendUSD, &item.NetROIUSD,
		); err != nil {
			continue
		}
		item.GeneratedAt, _ = time.Parse(time.RFC3339Nano, atRaw)
		out = append(out, item)
	}
	return out, nil
}

// RecordRun inserts an L2 offline replay or L3 live gate/quality run result.
func (s *Store) RecordRun(ctx context.Context, run EvalRun) (int64, error) {
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	}
	status := run.Status
	if status == "" {
		if run.Passed {
			status = "pass"
		} else {
			status = "fail"
		}
	}
	passed := 0
	if run.Passed {
		passed = 1
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO eval_runs(created_at, kind, suite, commit_sha, status, passed, score, summary, details_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.CreatedAt.UTC().Format(time.RFC3339Nano),
		run.Kind, run.Suite, run.CommitSHA, status, passed, run.Score, run.Summary, run.DetailsRaw,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ListRuns(ctx context.Context, limit int) ([]EvalRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, created_at, kind, suite, commit_sha, status, passed, score, summary, details_json
		FROM eval_runs
		ORDER BY created_at DESC
		LIMIT ?`, limit)
	if err != nil {
		// Backward-compatible fallback for read-only DBs without the status column.
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, created_at, kind, suite, commit_sha, '', passed, score, summary, details_json
			FROM eval_runs
			ORDER BY created_at DESC
			LIMIT ?`, limit)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	out := []EvalRun{}
	for rows.Next() {
		var item EvalRun
		var atRaw string
		var passed int
		if err := rows.Scan(
			&item.ID, &atRaw, &item.Kind, &item.Suite, &item.CommitSHA,
			&item.Status, &passed, &item.Score, &item.Summary, &item.DetailsRaw,
		); err != nil {
			continue
		}
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, atRaw)
		item.Passed = passed != 0
		if item.Status == "" {
			if item.Passed {
				item.Status = "pass"
			} else {
				item.Status = "fail"
			}
		}
		out = append(out, item)
	}
	return out, nil
}
