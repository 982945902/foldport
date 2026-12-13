package archive

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

var ErrFoldCursor = errors.New("invalid fold inventory cursor. Omit cursor for the first page, then copy next_cursor exactly. Do not supply a page number or offset.")

type FoldRecord struct {
	Ref         string `json:"ref"`
	Source      string `json:"source"`
	Topic       string `json:"topic"`
	Preview     string `json:"preview,omitempty"`
	OriginalRef string `json:"original_ref,omitempty"`
}

type FoldPage struct {
	Folds      []FoldRecord `json:"folds"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// ListFolds pages unique archive refs by descending entry ID. A continuation
// remains usable if the fold at the preceding page boundary expires.
func (s *Store) ListFolds(ctx context.Context, session, cursor string, limit int) (FoldPage, error) {
	if session == "" || limit < 1 || limit > 50 {
		return FoldPage{}, errors.New("fold inventory requires a session and limit 1–50")
	}
	ceiling := int64(math.MaxInt64)
	if cursor != "" {
		id, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != cursor {
			return FoldPage{}, ErrFoldCursor
		}
		ceiling = id - 1
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.id, e.ref, e.kind, substr(CASE e.kind
			WHEN 'history_block' THEN coalesce(s.topic, '')
			WHEN 'bili-summary' THEN CASE WHEN json_valid(m.body) THEN
				CASE WHEN json_type(m.body, '$.topic') = 'text' THEN json_extract(m.body, '$.topic') ELSE '' END
				ELSE '' END
			ELSE '' END, 1, 256),
			substr(CASE e.kind WHEN 'history_block' THEN coalesce(s.summary, '') WHEN 'bili-summary' THEN e.body ELSE '' END, 1, 160),
			coalesce(o.ref, '')
		FROM archive_entries e
		LEFT JOIN history_summaries s ON e.kind = 'history_block' AND s.rowid = (
			SELECT rowid FROM history_summaries WHERE session = e.session AND ref = e.ref ORDER BY rowid DESC LIMIT 1)
		LEFT JOIN archive_entries m ON e.kind = 'bili-summary' AND m.session = e.session AND m.ref = e.ref || ':metadata'
			AND m.kind = 'bili-block-record' AND (m.expires IS NULL OR m.expires > ?2)
		LEFT JOIN archive_entries o ON e.kind = 'bili-summary' AND o.session = e.session AND o.ref = e.ref || ':full'
			AND o.kind IN ('bili-original', 'bili-reconstructed') AND (o.expires IS NULL OR o.expires > ?2)
		WHERE e.session = ?1 AND e.id <= ?3 AND (e.expires IS NULL OR e.expires > ?2) AND (
			e.kind IN ('history_block', 'bili-summary') OR (
				e.kind IN ('bili-original', 'bili-reconstructed') AND e.ref GLOB 'b[0-9]*:full' AND NOT EXISTS (
					SELECT 1 FROM archive_entries b WHERE b.session = e.session AND b.ref = substr(e.ref, 1, length(e.ref) - 5)
					AND b.kind = 'bili-summary' AND (b.expires IS NULL OR b.expires > ?2))))
		ORDER BY e.id DESC LIMIT ?4`, session, time.Now().UnixMicro(), ceiling, limit+1)
	if err != nil {
		return FoldPage{}, err
	}
	defer rows.Close()
	page := FoldPage{Folds: []FoldRecord{}}
	var last int64
	for rows.Next() {
		if len(page.Folds) == limit {
			page.NextCursor = strconv.FormatInt(last, 10)
			break
		}
		var fold FoldRecord
		var kind, preview string
		if err := rows.Scan(&last, &fold.Ref, &kind, &fold.Topic, &preview, &fold.OriginalRef); err != nil {
			return FoldPage{}, err
		}
		fold.Source = "imported"
		if kind == "history_block" {
			fold.Source = "native"
		}
		fold.Topic = strings.TrimSpace(fold.Topic)
		if fold.Topic == "" {
			fold.Preview = strings.Join(strings.Fields(preview), " ")
		}
		page.Folds = append(page.Folds, fold)
	}
	return page, rows.Err()
}
