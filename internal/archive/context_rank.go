package archive

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"foldport/internal/textunit"
)

const contextWindow = 200

// ContextHit identifies both the search evidence and an actual recovery tool.
// Imported summaries may have a distinct original ref, such as b3:full.
type ContextHit struct {
	Ref          string `json:"ref"`
	Source       string `json:"source"`
	Title        string `json:"title"`
	Snippet      string `json:"snippet"`
	Tool         string `json:"tool"`
	OriginalRef  string `json:"original_ref,omitempty"`
	ContextMatch bool   `json:"-"`
}

type contextDoc struct {
	hit         ContextHit
	block, text string
	literal     int
	length      int
	freq        map[string]int
	score       float64
}

type contextQuery struct {
	terms, tokens     []string
	literals, needles []string
	wanted            map[string]bool
}

func newContextQuery(query string, withArchive bool) (contextQuery, error) {
	lower := contextLower(query)
	q := contextQuery{terms: strings.Fields(lower)}
	seen := make(map[string]bool)
	for _, term := range q.terms {
		if !seen[term] {
			q.literals = append(q.literals, term)
			seen[term] = true
		}
	}
	if !withArchive || len(q.terms) == 0 {
		return q, nil
	}
	var err error
	q.tokens, err = contextTokens(lower)
	q.wanted = make(map[string]bool, len(q.tokens))
	q.needles = q.literals
	for _, term := range q.tokens {
		q.wanted[term] = true
		if !seen[term] {
			q.needles = append(q.needles, term)
			seen[term] = true
		}
	}
	return q, err
}

func (q contextQuery) occurrences(lower string) int {
	n := 0
	for _, term := range q.terms {
		n += strings.Count(lower, term)
	}
	return n
}

// Map a match in the fully lowercased string to the original UTF-8 bytes.
// A dotted capital I expands to two code points, while e.g. Kelvin sign shrinks.
func originalSpan(text, lower string, start, end int) (int, int) {
	if text == lower || strings.IndexFunc(text, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		return start, end
	}
	lo, at := 0, 0
	for pos, r := range text {
		n := utf8.RuneLen(unicode.ToLower(r))
		if r == 'İ' {
			n = len("i\u0307")
		}
		at += n
		if at <= start {
			lo = pos + utf8.RuneLen(r)
		}
		if at >= end {
			return lo, pos + utf8.RuneLen(r)
		}
	}
	return lo, len(text)
}

func literalWindow(lower string, terms []string) evidenceMatch {
	cursors := make([]matchCursor, 0, 32)
	for i, term := range terms {
		cursors = append(cursors, matchCursor{needle: term, term: i})
	}
	return closestWindow(lower, cursors)
}

// Index the strongest cluster once. Keep separate excerpts for distant
// matches so a dense cluster cannot erase other terms from BM25 scoring.
func (q contextQuery) archiveText(body, title string) string {
	if textunit.End(body, 0, 2*contextWindow) == len(body) {
		return body + "\n" + title
	}
	lower := contextLower(body)
	match := literalWindow(lower, q.needles)
	type span struct{ start, end int }
	spans := make([]span, 0, 4)
	if match.windowTerms > 1 {
		start, end := match.bounds(body, lower, 80)
		spans = append(spans, span{start, end})
	}
	for _, needle := range q.needles {
		if match.windowTerms > 1 && strings.Contains(lower[match.start:match.end], needle) {
			continue
		}
		if idx := strings.Index(lower, needle); idx >= 0 {
			m := evidenceMatch{1, idx, idx + len(needle)}
			start, end := m.bounds(body, lower, 80)
			spans = append(spans, span{start, end})
		}
	}
	if len(spans) == 0 {
		return textunit.Prefix(body, contextWindow) + "\n" + title
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	var b strings.Builder
	end := 0
	for _, s := range spans {
		if s.end <= end {
			continue
		}
		if b.Len() > 0 && s.start > end {
			b.WriteString("\n…\n")
		}
		b.WriteString(body[max(end, s.start):s.end])
		end = s.end
	}
	b.WriteByte('\n')
	b.WriteString(title)
	return b.String()
}

func (q contextQuery) preview(text string) string {
	lower := contextLower(text)
	match := literalWindow(lower, q.literals)
	if match.windowTerms < 2 {
		// Without a cluster, preserve the first substantial query term
		// instead of preferring the shortest isolated match.
		for _, term := range q.literals {
			if textunit.Len(term) >= 2 {
				if i := strings.Index(lower, term); i >= 0 {
					match = evidenceMatch{1, i, i + len(term)}
					break
				}
			}
		}
		if match.windowTerms == 0 && len(q.needles) > len(q.literals) {
			match = literalWindow(lower, q.needles[len(q.literals):])
		}
	}
	start, end := match.bounds(text, lower, 90)
	s := strings.TrimSpace(text[start:end])
	if start > 0 {
		s = "…" + s
	}
	if end < len(text) {
		s += "…"
	}
	return s
}

func (q contextQuery) summarySnippet(text string, counts map[string]int) string {
	lower := contextLower(text)
	match := literalWindow(lower, q.literals)
	startAt, endAt := 0, len(lower)
	if match.windowTerms > 1 {
		startAt, endAt = match.start, match.end
	}
	best := ""
	pos := -1
	for _, term := range q.literals {
		i := strings.Index(lower[startAt:endAt], term)
		if i >= 0 && (pos < 0 || counts[term] < counts[best] || counts[term] == counts[best] && i < pos) {
			pos = i
			best = term
		}
	}
	if pos < 0 {
		s := textunit.Prefix(text, contextWindow)
		if len(s) < len(text) {
			s += "..."
		}
		return s
	}
	pos += startAt
	if match.windowTerms < 2 {
		match = evidenceMatch{1, pos, pos + len(best)}
	}
	start, end := match.bounds(text, lower, 80)
	a, b := originalSpan(text, lower, pos, pos+len(best))
	window := text[start:end]
	if b <= end {
		window = text[start:a] + "【" + text[a:b] + "】" + text[b:end]
	}
	if start > 0 {
		window = "... " + window
	}
	if end < len(text) {
		window += " ..."
	}
	return window
}

// Keep the literal summary order unless a Jev original actually scored.
// Within the combined ranking the tool role has weight .6 and blocks weight 1.
func (q contextQuery) rank(docs []*contextDoc, withArchive bool) ([]*contextDoc, error) {
	literal := make([]*contextDoc, 0, len(docs))
	df := make(map[string]int)
	length := 0
	for _, d := range docs {
		lower := contextLower(d.text)
		if d.hit.Source == "summary" {
			d.literal = q.occurrences(lower)
			if d.literal > 0 {
				literal = append(literal, d)
			}
		}
		if !withArchive || len(q.tokens) == 0 {
			continue
		}
		tokens, err := contextTokens(lower)
		if err != nil {
			return nil, err
		}
		d.length = len(tokens)
		length += d.length
		for _, t := range tokens {
			if q.wanted[t] {
				if d.freq == nil {
					d.freq = make(map[string]int)
				}
				if d.freq[t] == 0 {
					df[t]++
				}
				d.freq[t]++
			}
		}
	}
	slices.SortStableFunc(literal, func(a, b *contextDoc) int { return cmp.Compare(b.literal, a.literal) })
	if length == 0 {
		return literal, nil
	}
	avg := float64(length) / float64(len(docs))
	idf := make(map[string]float64, len(df))
	for t, n := range df {
		idf[t] = math.Log1p((float64(len(docs)-n) + .5) / (float64(n) + .5))
	}
	var ranked []*contextDoc
	archiveHit := false
	for _, d := range docs {
		base := 1.2 * (.25 + .75*float64(d.length)/avg)
		for _, t := range q.tokens {
			if f := float64(d.freq[t]); f != 0 {
				d.score += idf[t] * (2.2 * f) / (f + base)
			}
		}
		if d.hit.Source == "jev" {
			d.score *= .6
		}
		if d.score >= 1e-9 {
			ranked = append(ranked, d)
			archiveHit = archiveHit || d.hit.Source == "jev"
		}
	}
	if !archiveHit {
		return literal, nil
	}
	slices.SortStableFunc(ranked, func(a, b *contextDoc) int { return cmp.Compare(b.score, a.score) })
	for _, d := range literal {
		if d.score < 1e-9 {
			ranked = append(ranked, d)
		}
	}
	return ranked, nil
}
