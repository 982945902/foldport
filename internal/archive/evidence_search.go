package archive

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"math/bits"
	"slices"
	"strings"

	"foldport/internal/textunit"
)

type searchReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type evidenceMatch struct {
	windowTerms int
	start, end  int
}

// A cursor holds the next occurrence of a spelling. Alternate spellings
// share the latest start on their term's first cursor.
type matchCursor struct {
	needle string
	term   int
	end    int
	latest int
}

func (c *matchCursor) advance(lower string) {
	if i := strings.Index(lower[c.end:], c.needle); i >= 0 {
		c.end += i + len(c.needle)
	} else {
		c.end = -1
	}
}

func evidenceTerms(query string) []string {
	terms := strings.Fields(contextLower(query))
	unique := terms[:0]
	for _, term := range terms {
		if !slices.Contains(unique, term) {
			unique = append(unique, term)
		}
	}
	return unique[:min(len(unique), 32)]
}

func evidenceNeedles(term string) []string {
	if term == "oom" {
		return []string{term, "out of memory"}
	}
	return []string{term}
}

func evidenceCoverage(lower string, terms []string) uint32 {
	var mask uint32
	for i, term := range terms {
		for _, needle := range evidenceNeedles(term) {
			if strings.Contains(lower, needle) {
				mask |= 1 << i
				break
			}
		}
	}
	return mask
}

func matchEvidence(lower string, terms []string, mask uint32) evidenceMatch {
	// At most 32 distinct terms and one alternate spelling for OOM.
	cursors := make([]matchCursor, 0, 33)
	for i, term := range terms {
		if mask&(1<<i) == 0 {
			continue
		}
		group := len(cursors)
		for _, needle := range evidenceNeedles(term) {
			cursors = append(cursors, matchCursor{needle: needle, term: group})
		}
	}
	return closestWindow(lower, cursors)
}

// Merge occurrences by end offset. For a fixed right edge only the latest
// start of each distinct term can improve coverage or tighten the span.
func closestWindow(lower string, cursors []matchCursor) evidenceMatch {
	for i := range cursors {
		cursors[i].latest = -1
		cursors[i].advance(lower)
	}
	var best evidenceMatch
	for {
		var next *matchCursor
		active := 0
		for i := range cursors {
			if end := cursors[i].end; end >= 0 {
				active++
				if next == nil || end < next.end {
					next = &cursors[i]
				}
			}
		}
		if next == nil {
			return best
		}
		end := next.end
		start := end - len(next.needle)
		term := &cursors[next.term]
		term.latest = max(term.latest, start)
		count, bound := 0, -1
		const width = contextWindow - 30
		for _, c := range cursors {
			// UTF-8 uses one to three bytes per UTF-16 unit. Decode only
			// spans whose byte lengths don't settle the window test.
			if c.latest < 0 || end-c.latest > 3*width {
				continue
			}
			if end-c.latest > width {
				if bound < 0 {
					bound = textunit.Start(lower, end, width)
				}
				if c.latest < bound {
					continue
				}
			}
			count++
			start = min(start, c.latest)
		}
		if count > best.windowTerms || count == best.windowTerms && end-start < best.end-best.start {
			best = evidenceMatch{count, start, end}
		}
		// Once only this spelling remains, later occurrences can only
		// move farther from the last occurrences of every other term.
		if active == 1 {
			return best
		}
		next.advance(lower)
	}
}

func (m evidenceMatch) bounds(body, lower string, before int) (int, int) {
	if m.windowTerms == 0 {
		return 0, textunit.End(body, 0, contextWindow)
	}
	a, b := originalSpan(body, lower, m.start, m.end)
	start := textunit.Start(body, a, min(before, contextWindow-textunit.Len(body[a:b])))
	return start, textunit.End(body, start, contextWindow)
}

func evidenceSnippet(body, lower string, match evidenceMatch) string {
	start, end := match.bounds(body, lower, 80)
	if start == 0 && end == len(body) {
		return strings.TrimSpace(body)
	}
	// A retained hit must not keep the entire tool output alive.
	return strings.Clone(strings.TrimSpace(body[start:end]))
}

const importedEvidence = `SELECT ref,
	coalesce(json_extract(body,'$.contentType'),''), coalesce(json_extract(body,'$.role'),''),
	json_extract(body,'$.wireIndex'),
	coalesce(json_extract(body,'$.toolName'),''), coalesce(json_extract(body,'$.rawResponsesItem.call_id'),''),
	coalesce(json_extract(body,'$.text'),'')
FROM archive_entries WHERE session=?1 AND kind='bili-message-record' AND json_valid(body)
AND (expires IS NULL OR expires>?2) ORDER BY CAST(substr(ref,14) AS INTEGER)`

const standaloneEvidence = `SELECT e.ref,e.kind,e.body,coalesce(j.title,t.body,''),j.ref IS NOT NULL
FROM archive_entries e LEFT JOIN jev_search_originals j USING(session,ref)
LEFT JOIN archive_entries t ON e.kind='bili-ccr' AND t.session=e.session AND t.ref=e.ref||':ccr-title' AND t.kind='bili-ccr-title'
WHERE e.session=?1 AND e.kind IN ('tool','tool_output','tool_parts','bili-message','bili-ccr')
AND (e.expires IS NULL OR e.expires>?2) ORDER BY e.id DESC`

type evidenceHit struct {
	Hit
	title                   string
	coverage, context, body int
	windowTerms, span       int
	jev, projection         bool
}

type evidenceIndex struct {
	hits []evidenceHit
	keys map[string][sha256.Size]byte
}

type evidenceSeen struct {
	refs    map[string]bool
	content map[[sha256.Size]byte]bool
	index   evidenceIndex
}

func newEvidenceSeen(index evidenceIndex) evidenceSeen {
	return evidenceSeen{make(map[string]bool), make(map[[sha256.Size]byte]bool), index}
}

func (s evidenceSeen) add(ref, kind string) bool {
	key, hasContent := s.index.keys[ref]
	if kind == "bili-original" || kind == "bili-reconstructed" {
		ref = strings.TrimSuffix(ref, ":full")
	}
	if s.refs[ref] || hasContent && s.content[key] {
		return false
	}
	s.refs[ref] = true
	if hasContent {
		s.content[key] = true
	}
	return true
}

func evidenceOrder(a, b evidenceHit) int {
	if a.ContextMatch != b.ContextMatch {
		if a.ContextMatch {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(b.coverage, a.coverage), cmp.Compare(b.context, a.context),
		cmp.Compare(b.body, a.body), cmp.Compare(b.windowTerms, a.windowTerms), cmp.Compare(a.span, b.span))
}

type evidenceQuery struct {
	terms []string
	hits  map[[sha256.Size]byte]evidenceHit
}

type evidenceRow struct{ ref, kind, body, title string }

func (q evidenceQuery) add(r evidenceRow, key [sha256.Size]byte, lower string, call, interpretation uint32, jev bool) {
	body := evidenceCoverage(lower, q.terms)
	coverage := bits.OnesCount32(body | call | interpretation)
	// A loose call match cannot by itself make unrelated output evidence.
	if coverage < max(1, len(q.terms)-1) || body == 0 && bits.OnesCount32(interpretation) < len(q.terms) {
		return
	}
	match := matchEvidence(lower, q.terms, body)
	contextTerms := bits.OnesCount32(interpretation)
	contextMatch := len(q.terms) >= 3 && contextTerms >= len(q.terms)-1 && interpretation&^(body|call) != 0
	hit := evidenceHit{Hit: Hit{Ref: r.ref, Kind: r.kind, Snippet: evidenceSnippet(r.body, lower, match), ContextMatch: contextMatch},
		title: r.title, coverage: coverage, context: contextTerms, body: bits.OnesCount32(body),
		windowTerms: match.windowTerms, span: match.end - match.start, jev: jev}
	if previous, ok := q.hits[key]; !ok || evidenceOrder(hit, previous) < 0 {
		q.hits[key] = hit
	}
}

// SearchEntries ranks a bounded, already authorized snapshot locally. Keep
// identical messages at distinct locations so the caller can inspect either.
func SearchEntries(entries []Entry, query string, limit int) []Hit {
	phrase, quoted := searchPhrase(query)
	terms := evidenceTerms(phrase)
	if quoted {
		terms = []string{contextLower(phrase)}
	}
	if len(terms) == 0 || limit < 1 || strings.TrimSpace(phrase) == "" || phrase == `""` {
		return []Hit{}
	}
	q := evidenceQuery{terms: terms, hits: make(map[[sha256.Size]byte]evidenceHit)}
	for _, e := range entries {
		q.add(evidenceRow{ref: e.Ref, kind: e.Kind, body: e.Text}, sha256.Sum256([]byte(e.Ref)), contextLower(e.Text), 0, 0, false)
	}
	ranked := make([]evidenceHit, 0, len(q.hits))
	for _, e := range entries {
		if hit, ok := q.hits[sha256.Sum256([]byte(e.Ref))]; ok {
			ranked = append(ranked, hit)
		}
	}
	slices.SortStableFunc(ranked, evidenceOrder)
	out := make([]Hit, min(limit, len(ranked)))
	for i := range out {
		out[i] = ranked[i].Hit
	}
	return out
}

func searchEvidence(ctx context.Context, reader searchReader, session, query string, now int64, includeJev bool, omit []string) (evidenceIndex, error) {
	terms := evidenceTerms(query)
	if len(terms) == 0 {
		return evidenceIndex{}, nil
	}
	var querySet = [...]evidenceQuery{{terms: terms}}
	var indexes [1]evidenceIndex
	err := scanEvidence(ctx, reader, session, now, includeJev, omit, querySet[:], indexes[:])
	return indexes[0], err
}

// scanEvidence reads each source once and shares normalized text and content keys.
// Imported receipts can match their linked call and adjacent interpretation,
// while each query ranks and excerpts the original tool results independently.
func scanEvidence(ctx context.Context, reader searchReader, session string, now int64, includeJev bool, omit []string, queries []evidenceQuery, indexes []evidenceIndex) error {
	for i := range queries {
		queries[i].hits = make(map[[sha256.Size]byte]evidenceHit)
	}
	keys := make(map[string][sha256.Size]byte)
	remember := func(r evidenceRow) [sha256.Size]byte {
		key := sha256.Sum256([]byte(r.body))
		keys[r.ref] = key
		return key
	}
	var pending evidenceRow
	var pendingWire sql.NullInt64
	var call [MaxSearchBatchItems]uint32
	addPending := func(interpretation string) {
		if pending.body == "" {
			return
		}
		key := remember(pending)
		lower := contextLower(pending.body)
		interpretation = contextLower(interpretation)
		for i, q := range queries {
			q.add(pending, key, lower, call[i], evidenceCoverage(interpretation, q.terms), false)
		}
	}

	rows, err := reader.QueryContext(ctx, importedEvidence, session, now)
	if err != nil {
		return err
	}
	calls := make(map[string][MaxSearchBatchItems]uint32)
	for rows.Next() {
		var ref, kind, role, name, id, body string
		var wire sql.NullInt64
		if err := rows.Scan(&ref, &kind, &role, &wire, &name, &id, &body); err != nil {
			rows.Close()
			return err
		}
		if pending.ref != "" {
			var interpretation string
			adjacent := !pendingWire.Valid || !wire.Valid || wire.Int64 == pendingWire.Int64+1
			if adjacent && role == "assistant" && (kind == "text" || kind == "reasoning") {
				interpretation = body
			}
			addPending(interpretation)
			pending = evidenceRow{}
		}
		switch kind {
		case "tool-call":
			if id != "" {
				lower := contextLower(body)
				var coverage [MaxSearchBatchItems]uint32
				for i, q := range queries {
					coverage[i] = evidenceCoverage(lower, q.terms)
				}
				calls[id] = coverage
			}
		case "tool-result":
			call = calls[id]
			delete(calls, id)
			if role == "tool" && !archiveReadback(name) {
				pending = evidenceRow{ref, "bili-message-record", body, name}
				pendingWire = wire
			} else {
				keys[ref] = sha256.Sum256([]byte(body))
			}
		}
	}
	addPending("")
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = reader.QueryContext(ctx, standaloneEvidence, session, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r evidenceRow
		var jev bool
		if err := rows.Scan(&r.ref, &r.kind, &r.body, &r.title, &jev); err != nil {
			return err
		}
		switch r.kind {
		case "bili-message", "bili-ccr":
			if r.body == "" || r.kind == "bili-ccr" && !includeJev {
				continue
			}
			key := remember(r)
			jev := r.kind == "bili-ccr"
			for _, q := range queries {
				if hit, ok := q.hits[key]; ok && (!hit.projection || jev && !hit.jev) {
					hit.Ref, hit.Kind, hit.title, hit.jev, hit.projection = r.ref, r.kind, r.title, jev, true
					q.hits[key] = hit
				}
			}
		case "tool_parts":
			r.body, err = evidenceToolText(r.body)
			if err != nil {
				continue
			}
			fallthrough
		default:
			if !includeJev && jev {
				continue
			}
			key := sha256.Sum256([]byte(r.body))
			readback := archiveReadback(r.title) || searchResultJSON(r.body)
			if r.body != "" || readback {
				keys[r.ref] = key
			}
			if r.body == "" || readback {
				continue
			}
			var lower, title string
			for _, q := range queries {
				if _, hasContext := q.hits[key]; hasContext {
					continue
				}
				if lower == "" {
					lower, title = contextLower(r.body), contextLower(r.title)
				}
				q.add(r, key, lower, evidenceCoverage(title, q.terms), 0, jev)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, q := range queries {
		index := evidenceIndex{keys: keys}
		seen := newEvidenceSeen(index)
		for _, ref := range omit {
			seen.add(ref, "")
		}
		for key, hit := range q.hits {
			if !seen.content[key] && !seen.refs[hit.Ref] {
				index.hits = append(index.hits, hit)
			}
		}
		slices.SortFunc(index.hits, func(a, b evidenceHit) int {
			return cmp.Or(evidenceOrder(a, b), cmp.Compare(a.Ref, b.Ref))
		})
		indexes[i] = index
	}
	return nil
}

func archiveReadback(tool string) bool {
	switch tool {
	case "search_context", "foldport_search_context", "foldport_search", "retrieve", "foldport_retrieve", "acp_retrieve", "decompress", "foldport_expand", "compress", "foldport_compress":
		return true
	}
	return false
}

func searchResultJSON(body string) bool {
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, `[{`) || !strings.Contains(body, `"snippet"`) || !strings.Contains(body, `"ref"`) {
		return false
	}
	var hits []struct{ Ref, Snippet string }
	return json.Unmarshal([]byte(body), &hits) == nil && len(hits) > 0 && hits[0].Ref != "" && hits[0].Snippet != ""
}

func evidenceToolText(body string) (string, error) {
	var parts []struct{ Text string }
	if err := json.Unmarshal([]byte(body), &parts); err != nil {
		return "", err
	}
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return b.String(), nil
}
