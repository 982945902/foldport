package promptstats

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

const ompHandoffSchema = `CREATE TABLE IF NOT EXISTS omp_handoff_sources (
	storage_group TEXT NOT NULL,
	session TEXT NOT NULL,
	boundary TEXT NOT NULL,
	forwarded_at INTEGER NOT NULL,
	source BLOB NOT NULL,
	PRIMARY KEY (storage_group, session, boundary)
) WITHOUT ROWID;`

type HandoffFold struct {
	Ref  string `json:"ref"`
	Text string `json:"text"`
}

type HandoffSource struct {
	Tip   string        `json:"tip"`
	Folds []HandoffFold `json:"folds"`
}

// Keep the last successful main request per boundary. Post-compaction
// requests must not overwrite the source needed to recover the handoff.
func (s *Store) RecordHandoffSource(ctx context.Context, group, session, boundary string, at time.Time, source HandoffSource) error {
	body, err := json.Marshal(source)
	if err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO omp_handoff_sources
			(storage_group, session, boundary, forwarded_at, source) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (storage_group, session, boundary) DO UPDATE SET
				forwarded_at = excluded.forwarded_at, source = excluded.source
			WHERE excluded.forwarded_at > forwarded_at`, group, session, boundary, at.UnixNano(), body)
		return err
	})
}

func (s *Store) ReadHandoffSource(ctx context.Context, group, session, boundary string) (HandoffSource, error) {
	var source HandoffSource
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT source FROM omp_handoff_sources
		WHERE storage_group = ? AND session = ? AND boundary = ?`, group, session, boundary).Scan(&body)
	if err == nil {
		err = json.Unmarshal(body, &source)
	}
	return source, err
}
