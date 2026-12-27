package promptstats

import (
	"context"
	"database/sql"
	"time"
)

const ompSideSchema = `CREATE TABLE IF NOT EXISTS prompt_side_metrics (
	session TEXT NOT NULL,
	purpose TEXT NOT NULL,
	requests INTEGER NOT NULL,
	measured_requests INTEGER NOT NULL,
	input_tokens INTEGER NOT NULL,
	cached_tokens INTEGER NOT NULL,
	latest_at INTEGER NOT NULL,
	PRIMARY KEY (session, purpose)
) WITHOUT ROWID;`

// SideMetric tracks a parent OMP session's side requests since tagging began.
type SideMetric struct {
	Purpose          string    `json:"purpose"`
	Requests         int64     `json:"requests"`
	MeasuredRequests int64     `json:"measuredRequests"`
	InputTokens      int64     `json:"inputTokens"`
	CachedTokens     int64     `json:"cachedTokens"`
	LatestAt         time.Time `json:"latestAt"`
}

func (s *Store) RecordSide(ctx context.Context, session, purpose string, at time.Time, input, cached *int64) error {
	var measured, inputTokens, cachedTokens int64
	if input != nil {
		measured, inputTokens = 1, *input
	}
	if cached != nil {
		cachedTokens = *cached
	}
	return s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO prompt_side_metrics
			(session, purpose, requests, measured_requests, input_tokens, cached_tokens, latest_at)
			VALUES (?, ?, 1, ?, ?, ?, ?)
			ON CONFLICT (session, purpose) DO UPDATE SET
				requests = requests + 1,
				measured_requests = measured_requests + excluded.measured_requests,
				input_tokens = input_tokens + excluded.input_tokens,
				cached_tokens = cached_tokens + excluded.cached_tokens,
				latest_at = max(latest_at, excluded.latest_at)`,
			session, purpose, measured, inputTokens, cachedTokens, at.UnixNano())
		return err
	})
}

// ReadSideMetrics also accepts a read-only database created by an older gateway.
func ReadSideMetrics(ctx context.Context, db *sql.DB, session string) ([]SideMetric, error) {
	var installed bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
		WHERE type='table' AND name='prompt_side_metrics')`).Scan(&installed); err != nil || !installed {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT purpose, requests, measured_requests, input_tokens, cached_tokens, latest_at
		FROM prompt_side_metrics WHERE session=? ORDER BY purpose`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var metrics []SideMetric
	for rows.Next() {
		var metric SideMetric
		var latest int64
		if err := rows.Scan(&metric.Purpose, &metric.Requests, &metric.MeasuredRequests, &metric.InputTokens, &metric.CachedTokens, &latest); err != nil {
			return nil, err
		}
		metric.LatestAt = time.Unix(0, latest).UTC()
		metrics = append(metrics, metric)
	}
	return metrics, rows.Err()
}
