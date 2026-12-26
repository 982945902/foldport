package promptstats

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
)

const (
	maxReplayBytes       = 8 << 20
	maxReplayStoredBytes = 64 << 20
	replayPerSession     = 32
	replayTotal          = 128
)

const replaySchema = `
CREATE TABLE IF NOT EXISTS prompt_replay_bodies (
	storage_group TEXT NOT NULL,
	session TEXT NOT NULL,
	digest BLOB NOT NULL,
	body BLOB NOT NULL CHECK (length(body) BETWEEN 1 AND 9 * 1024 * 1024),
	PRIMARY KEY (storage_group,session,digest)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS prompt_replays (
	storage_group TEXT NOT NULL,
	session TEXT NOT NULL,
	request_id TEXT NOT NULL,
	at INTEGER NOT NULL,
	digest BLOB NOT NULL,
	PRIMARY KEY (storage_group,session,request_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS prompt_replays_session_at ON prompt_replays(storage_group,session,at DESC,request_id DESC);
CREATE INDEX IF NOT EXISTS prompt_replays_at ON prompt_replays(at DESC,storage_group,session,request_id);
CREATE INDEX IF NOT EXISTS prompt_replays_digest ON prompt_replays(storage_group,session,digest);`

func writeReplay(ctx context.Context, tx *sql.Tx, group, session string, snap Snapshot) error {
	if len(snap.SentContext) == 0 || len(snap.SentContext) > maxReplayBytes || group == "" || session == "" {
		return nil
	}
	digest := sha256.Sum256(snap.SentContext)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prompt_replay_bodies WHERE storage_group=? AND session=? AND digest=?)`, group, session, digest[:]).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		var encoded bytes.Buffer
		writer, err := gzip.NewWriterLevel(&encoded, gzip.BestSpeed)
		if err != nil {
			return err
		}
		if _, err := writer.Write(snap.SentContext); err != nil {
			return err
		}
		if err := writer.Close(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO prompt_replay_bodies VALUES (?,?,?,?)`, group, session, digest[:], encoded.Bytes()); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO prompt_replays VALUES (?,?,?,?,?)`, group, session, snap.Capture.ID, snap.At.UnixNano(), digest[:]); err != nil {
		return err
	}
	return PruneReplay(ctx, tx, "main", group, session)
}

// PruneReplay bounds the replay store after a capture or session restore.
// schema is the caller's static SQLite schema name.
func PruneReplay(ctx context.Context, tx *sql.Tx, schema, group, session string) error {
	refs, bodies := schema+".prompt_replays", schema+".prompt_replay_bodies"
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+refs+` WHERE storage_group=?1 AND session=?2 AND request_id IN
		(SELECT request_id FROM `+refs+` WHERE storage_group=?1 AND session=?2 ORDER BY at DESC,request_id DESC LIMIT -1 OFFSET ?3)`, group, session, replayPerSession); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+refs+` WHERE (storage_group,session,request_id) IN
		(SELECT storage_group,session,request_id FROM `+refs+` ORDER BY at DESC,storage_group,session,request_id LIMIT -1 OFFSET ?)`, replayTotal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `WITH ranked_bodies AS (
		SELECT body.storage_group,body.session,body.digest,
			sum(length(body.body)) OVER (ORDER BY max(ref.at) DESC,body.storage_group,body.session,body.digest ROWS UNBOUNDED PRECEDING) AS kept_bytes
		FROM `+bodies+` AS body JOIN `+refs+` AS ref USING(storage_group,session,digest)
		GROUP BY body.storage_group,body.session,body.digest
	) DELETE FROM `+refs+` WHERE (storage_group,session,digest) IN (
		SELECT storage_group,session,digest FROM ranked_bodies WHERE kept_bytes>?
	)`, maxReplayStoredBytes); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM `+bodies+` AS body WHERE NOT EXISTS
		(SELECT 1 FROM `+refs+` AS ref WHERE ref.storage_group=body.storage_group AND ref.session=body.session AND ref.digest=body.digest)`)
	return err
}

// ReadReplay returns the exact bytes retained for a request within the specified session.
func ReadReplay(ctx context.Context, db *sql.DB, group, session, id string) ([]byte, error) {
	var present bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='prompt_replays')`).Scan(&present); err != nil {
		return nil, err
	}
	if !present {
		return nil, sql.ErrNoRows
	}
	var encoded []byte
	if err := db.QueryRowContext(ctx, `SELECT body FROM prompt_replays JOIN prompt_replay_bodies USING(storage_group,session,digest)
		WHERE storage_group=? AND session=? AND request_id=?`, group, session, id).Scan(&encoded); err != nil {
		return nil, err
	}
	reader, err := gzip.NewReader(bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	body, err := io.ReadAll(io.LimitReader(reader, maxReplayBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxReplayBytes {
		return nil, errors.New("replay exceeds the maximum decoded size")
	}
	return body, nil
}
