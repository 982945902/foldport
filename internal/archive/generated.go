package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// GeneratedFold carries a span revalidated on the current request. Source is
// the original wire slice between the first and last items, without brackets.
type GeneratedFold struct {
	FoldSubmission
	First, Past int
	Source      []byte
}

// CommitGeneratedFolds writes originals and summaries in the same transaction.
// It never borrows the mutable legacy offer table. A manual submission can
// land between planning and publication, so recheck the live placements under
// the writer lock and let the next projection pick up any winning submission.
func (s *Store) CommitGeneratedFolds(ctx context.Context, session string, ttl time.Duration, units []FoldOffer, batch []GeneratedFold) ([]string, error) {
	if strings.TrimSpace(session) == "" || ttl < 0 || len(batch) == 0 {
		return nil, errors.New("generated folds require ranges, a session and nonnegative TTL")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	live, err := matchSummaries(ctx, tx, session, now.UnixMicro(), units)
	if err != nil {
		return nil, err
	}
	refs := make([]string, len(batch))
	h := sha256.New()
	var scratch [8192]byte
	var earliest int64
	for i, f := range batch {
		for _, v := range live {
			if f.First < v.Past && v.First < f.Past {
				return nil, errStaleFold
			}
		}
		var body strings.Builder
		body.Grow(len(f.Source) + 2)
		body.WriteByte('[')
		body.Write(f.Source)
		body.WriteByte(']')
		ref, retained, err := saveFold(ctx, tx, session, ttl, now, f.FoldSubmission, body.String(), sql.NullInt64{}, h, scratch[:])
		if err != nil {
			return nil, err
		}
		if retained.Valid && (earliest == 0 || retained.Int64 < earliest) {
			earliest = retained.Int64
		}
		if err := coverFoldGrants(ctx, tx, session, f.First, f.Past, f.StartRef, f.EndRef); err != nil {
			return nil, err
		}
		refs[i] = ref
	}
	if earliest != 0 && earliest <= time.Now().UnixMicro() {
		return nil, errStaleFold
	}
	return refs, tx.Commit()
}
