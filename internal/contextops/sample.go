package contextops

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const (
	jsonSample = "[Sampled JSON records]\n"
	diffSample = "[Sampled diff hunks]\n"
	logSample  = "[Sampled log lines]\n"
)

func sampleToolOutput(text, strategy string, budget int) string {
	if strategy == "auto" || strategy == "json" {
		if out := sampleJSON(text, budget); out != "" || strategy == "json" {
			return out
		}
	}
	if strategy == "auto" || strategy == "diff" {
		if out := sampleDiff(text, budget); out != "" || strategy == "diff" {
			return out
		}
	}
	if strategy == "auto" || strategy == "log" {
		return sampleLog(text, budget, strategy == "log")
	}
	return ""
}

var (
	errorWord = regexp.MustCompile(`(?i)\b(?:errors?|err|fail(?:ed|ure|ures)?|panic(?:ked)?|fatal|critical|exception|traceback|denied|timeout|timed out|unhealthy|unavailable|corrupt(?:ed)?|segfault|aborted)\b|[[:alpha:]]+(?:Error|Exception)\b|\b(?:status(?:_code)?[ =:"]+|HTTP/[\d.]+"? +)[45]\d\d\b`)
	warnWord  = regexp.MustCompile(`(?i)\b(?:warn(?:ing)?|deprecated|retry(?:ing)?|skipped|degraded|unexpected)\b`)
)

// Return a byte offset as well as a rank so long lines can quote the diagnosis.
func diagnostic(s string) (rank, offset int) {
	if hit := errorWord.FindStringIndex(s); hit != nil {
		return 2, hit[0]
	}
	if hit := warnWord.FindStringIndex(s); hit != nil {
		return 1, hit[0]
	}
	return 0, 0
}

// Normalize case and decimal runs so timestamps, counters and numeric IDs
// don't turn every occurrence of the same event into a new log pattern.
func patternHash(s string) uint64 {
	const prime = 1099511628211
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			c = '#'
			for i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
				i++
			}
		case c >= 'A' && c <= 'Z':
			c += 'a' - 'A'
		}
		h = (h ^ uint64(c)) * prime
	}
	return h ^ h>>32
}

type sampleRow struct {
	text   string
	number int
	rank   int
	focus  int
}

// Hash buckets bound working storage even when every record is different.
// Collisions affect estimated rarity, but never displace a higher severity.
type patternBucket struct {
	row   sampleRow
	hash  uint64
	count int
}

type rowPatterns [512]patternBucket

func (p *rowPatterns) add(hash uint64, row sampleRow) (repeated bool) {
	// A short probe separates ordinary hash collisions without growing the
	// table or doing unbounded work on high-cardinality inputs.
	start := int(hash % uint64(len(p)))
	b := &p[start]
	for i := range 4 {
		candidate := &p[(start+i)%len(p)]
		if candidate.count == 0 || candidate.hash == hash {
			b = candidate
			break
		}
	}
	repeated = b.count != 0 && b.hash == hash
	if b.count == 0 || row.rank > b.row.rank {
		b.row, b.hash = row, hash
	}
	b.count++
	return repeated
}

func (p *rowPatterns) render(heading string, budget int) string {
	var rows []*patternBucket
	for i := range p {
		if p[i].count > 0 {
			rows = append(rows, &p[i])
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.row.rank != b.row.rank {
			return a.row.rank > b.row.rank
		}
		if a.count != b.count {
			return a.count < b.count
		}
		return a.row.number < b.row.number
	})
	var out strings.Builder
	out.WriteString(heading)
	for i, b := range rows {
		label := fmt.Sprintf("#%d ", b.row.number)
		room := budget - out.Len() - len(label) - 1
		if room < 12 {
			break
		}
		if i+1 < len(rows) && room >= 96 {
			room -= room / 3 // one long line must not crowd out every other pattern
		}
		out.WriteString(label)
		out.WriteString(focusedExcerpt(b.row.text, b.row.focus, room))
		out.WriteByte('\n')
	}
	if out.Len() == len(heading) {
		return ""
	}
	return out.String()
}

// Keep UTF-8 boundaries and mark both ends of a partial source span.
func focusedExcerpt(s string, focus, budget int) string {
	if len(s) <= budget {
		return s
	}
	const ellipsis = "…"
	if budget < 2*len(ellipsis)+4 {
		return prefix(s, budget)
	}
	if focus < budget/2 {
		return prefix(s, budget-len(ellipsis)) + ellipsis
	}
	before := suffix(s[:focus], budget/4)
	after := prefix(s[focus:], budget-len(before)-2*len(ellipsis))
	if len(after) == len(s)-focus {
		return ellipsis + suffix(s, budget-len(ellipsis))
	}
	return ellipsis + before + after + ellipsis
}

func sampleLog(text string, budget int, force bool) string {
	if !force && !strings.Contains(text, "\n") {
		return ""
	}
	var patterns rowPatterns
	lines, nonempty := 0, 0
	var diagnosticFound, repeated bool
	for rest := text; rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		lines++
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		nonempty++
		rank, focus := diagnostic(line)
		seen := patterns.add(patternHash(line), sampleRow{line, lines, rank, focus})
		repeated = repeated || seen
		diagnosticFound = diagnosticFound || rank > 0
	}
	if !force && (nonempty < 2 || (!diagnosticFound && !repeated)) {
		return ""
	}
	return patterns.render(fmt.Sprintf("%s%d lines\n", logSample, lines), budget)
}
