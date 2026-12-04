package archive

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// LoadOfferNotices reads a session's prompt replay journal without renewing any grants.
func (s *Store) LoadOfferNotices(ctx context.Context, session, profile string) ([]byte, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT body FROM history_offer_notices
		WHERE session=? AND profile=? AND (expires IS NULL OR expires>?)`, session, profile, time.Now().UnixMicro()).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return body, err
}

// SaveOfferNotices records the exact developer messages issued by history projection.
func (s *Store) SaveOfferNotices(ctx context.Context, session, profile string, body []byte, ttl time.Duration) error {
	var expires any
	if ttl > 0 {
		expires = time.Now().Add(ttl).UnixMicro()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO history_offer_notices(session,profile,body,expires) VALUES(?,?,?,?)
		ON CONFLICT(session,profile) DO UPDATE SET body=excluded.body, expires=excluded.expires`, session, profile, body, expires)
	return err
}
