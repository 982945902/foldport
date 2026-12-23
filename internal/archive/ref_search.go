package archive

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"foldport/internal/textunit"
)

// RefHit locates a match in the original archived text.
type RefHit struct {
	Hit
	Line   int `json:"line"`
	Offset int `json:"offset"`
}

// searchPhrase recognizes the quoted search form used by archive tools.
func searchPhrase(query string) (string, bool) {
	query = strings.TrimSpace(query)
	if len(query) > 2 && query[0] == '"' && query[len(query)-1] == '"' && !strings.Contains(query[1:len(query)-1], `"`) {
		return query[1 : len(query)-1], true
	}
	return query, false
}

// SearchRef scans one live entry for literal matches in source order.
func (s *Store) SearchRef(ctx context.Context, session, ref, query string, limit int) ([]RefHit, error) {
	if len(query) > 8192 {
		return nil, errors.New("literal query must be at most 8192 bytes")
	}
	phrase, _ := searchPhrase(query)
	if phrase == `""` || strings.TrimSpace(phrase) == "" {
		return nil, errors.New("literal query must not be empty")
	}
	if limit <= 0 {
		limit = 10
	}
	limit = min(limit, 100)
	entry, err := s.Get(ctx, session, ref)
	if err != nil {
		return nil, err
	}
	return literalHits(entry, phrase, limit)
}

// LiteralHits searches an already authorized original without looking up
// its ID in the caller's private archive.
func LiteralHits(entry Entry, query string, limit int) ([]RefHit, error) {
	phrase, _ := searchPhrase(query)
	if len(query) > 8192 || strings.TrimSpace(phrase) == "" || phrase == `""` || limit < 1 || limit > 100 {
		return nil, errors.New("invalid literal search bounds")
	}
	return literalHits(entry, phrase, limit)
}

func literalHits(entry Entry, phrase string, limit int) ([]RefHit, error) {
	pattern, err := regexp.Compile("(?i)" + regexp.QuoteMeta(phrase))
	if err != nil {
		return nil, err
	}
	matches := pattern.FindAllStringIndex(entry.Text, limit)
	hits := make([]RefHit, 0, len(matches))
	line, previous := 1, 0
	for _, match := range matches {
		offset, end := match[0], match[1]
		line += strings.Count(entry.Text[previous:offset], "\n")
		previous = offset
		start := textunit.Start(entry.Text, offset, min(80, contextWindow-textunit.Len(entry.Text[offset:end])))
		snippet := entry.Text[start:textunit.End(entry.Text, start, contextWindow)]
		hits = append(hits, RefHit{
			Hit:  Hit{Ref: entry.Ref, Kind: entry.Kind, Snippet: strings.TrimSpace(snippet)},
			Line: line, Offset: offset,
		})
	}
	return hits, nil
}
