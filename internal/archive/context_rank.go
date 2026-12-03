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
	terms, tokens, needles []string
	wanted                 map[string]bool
}

func newContextQuery(query string, withArchive bool) (contextQuery, error) {
	lower := contextLower(query)
	q := contextQuery{terms: strings.Fields(lower)}
	if !withArchive || len(q.terms) == 0 {
		return q, nil
	}
	var err error
	q.tokens, err = contextTokens(lower)
	q.wanted = make(map[string]bool, len(q.tokens))
	seen := make(map[string]bool)
	for _, list := range [][]string{q.terms, q.tokens} {
		for _, term := range list {
			if !seen[term] {
				q.needles = append(q.needles, term)
				seen[term] = true
			}
		}
	}
	for _, term := range q.tokens {
		q.wanted[term] = true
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

// The fork indexes a bounded window at the first occurrence of each needle.
// Only the excerpts and query-term frequencies are kept after reading a large row.
func (q contextQuery) archiveText(body, title string) string {
	if textunit.End(body, 0, 2*contextWindow) == len(body) {
		return body + "\n" + title
	}
	lower := contextLower(body)
	var offsets []int
	for _, needle := range q.needles {
		if idx := strings.Index(lower, needle); idx >= 0 {
			start, _ := originalSpan(body, lower, idx, idx+len(needle))
			offsets = append(offsets, start)
		}
	}
	if len(offsets) == 0 {
		return textunit.Prefix(body, contextWindow) + "\n" + title
	}
	slices.Sort(offsets)
	var b strings.Builder
	end := 0
	for _, offset := range offsets {
		if offset < end {
			continue
		}
		start := max(end, textunit.Start(body, offset, 80))
		end = textunit.End(body, start, contextWindow)
		if b.Len() > 0 {
			b.WriteString("\n…\n")
		}
		b.WriteString(body[start:end])
	}
	b.WriteByte('\n')
	b.WriteString(title)
	return b.String()
}

func (q contextQuery) preview(text string) string {
	lower := contextLower(text)
	for _, term := range q.terms {
		if textunit.Len(term) < 2 {
			continue
		}
		if i := strings.Index(lower, term); i >= 0 {
			pos, _ := originalSpan(text, lower, i, i+len(term))
			start := textunit.Start(text, pos, 90)
			end := textunit.End(text, start, contextWindow)
			s := strings.TrimSpace(text[start:end])
			if start > 0 {
				s = "…" + s
			}
			if end < len(text) {
				s += "…"
			}
			return s
		}
	}
	return textunit.Prefix(text, contextWindow)
}

func (q contextQuery) summarySnippet(text string, counts map[string]int) string {
	lower := contextLower(text)
	best := ""
	pos := -1
	for _, term := range q.terms {
		i := strings.Index(lower, term)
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
	lo, _ := originalSpan(text, lower, pos, pos+len(best))
	start := textunit.Start(text, lo, 80)
	end := textunit.End(text, start, contextWindow)
	window := text[start:end]
	folded := contextLower(window)
	if i := strings.Index(folded, best); i >= 0 {
		a, b := originalSpan(window, folded, i, i+len(best))
		window = window[:a] + "【" + window[a:b] + "】" + window[b:]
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
