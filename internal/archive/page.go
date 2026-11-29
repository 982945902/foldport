package archive

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"
)

// Page offsets refer to the original UTF-8 bytes, not runes or JSON transport bytes.
type Page struct {
	Ref    string `json:"ref"`
	Kind   string `json:"kind"`
	Offset int    `json:"offset"`
	Total  int    `json:"total_bytes"`
	Next   int    `json:"next_offset,omitempty"`
	Text   string `json:"text"`
}

var ErrPageRange = errors.New("offset must be a UTF-8 boundary in the entry; max_bytes must be 4–262144")

func (s *Store) ReadPage(ctx context.Context, session, ref string, offset, maxBytes int) (Page, error) {
	if offset < 0 || maxBytes < utf8.UTFMax || maxBytes > 262144 {
		return Page{}, ErrPageRange
	}
	p := Page{Ref: ref, Offset: offset}
	err := s.db.QueryRowContext(ctx, `SELECT kind, length(CAST(body AS BLOB)), substr(CAST(body AS BLOB), ? + 1, ?) FROM archive_entries
		WHERE session = ? AND ref = ? AND (expires IS NULL OR expires > ?)`, offset, maxBytes, session, ref, time.Now().UnixMicro()).Scan(&p.Kind, &p.Total, &p.Text)
	if err != nil {
		return Page{}, err
	}
	if offset > p.Total || (len(p.Text) != 0 && !utf8.RuneStart(p.Text[0])) {
		return Page{}, ErrPageRange
	}
	if offset+len(p.Text) < p.Total {
		start := len(p.Text) - 1
		for start > 0 && !utf8.RuneStart(p.Text[start]) {
			start--
		}
		if start >= 0 && !utf8.FullRuneInString(p.Text[start:]) {
			p.Text = p.Text[:start]
		}
		p.Next = offset + len(p.Text)
	}
	return p, nil
}
