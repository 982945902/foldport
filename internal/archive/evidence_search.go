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
	terms       uint32
	windowTerms int
	start, end  int
}

type evidenceOccurrence struct {
	start, end int
	term       int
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
	var occurrences []evidenceOccurrence
	for i, term := range terms {
		if mask&(1<<i) == 0 {
			continue
		}
		for _, needle := range evidenceNeedles(term) {
			for offset := 0; offset < len(lower); {
				index := strings.Index(lower[offset:], needle)
				if index < 0 {
					break
				}
				start := offset + index
				offset = start + len(needle)
				occurrences = append(occurrences, evidenceOccurrence{start, offset, i})
			}
		}
	}
	slices.SortFunc(occurrences, func(a, b evidenceOccurrence) int { return cmp.Compare(a.end, b.end) })
	best := evidenceMatch{terms: mask}
	var positions [32]int
	for i := range positions {
		positions[i] = -1
	}
	for _, occurrence := range occurrences {
		positions[occurrence.term] = max(positions[occurrence.term], occurrence.start)
		bound := textunit.Start(lower, occurrence.end, contextWindow-30)
		count, start := 0, occurrence.start
		for _, position := range positions[:len(terms)] {
			if position >= bound {
				count++
				start = min(start, position)
			}
		}
		if count > best.windowTerms || count == best.windowTerms && occurrence.end-start < best.end-best.start {
			best.windowTerms, best.start, best.end = count, start, occurrence.end
		}
	}
	return best
}

func evidenceSnippet(body, lower string, match evidenceMatch) string {
	start, end := 0, textunit.End(body, 0, contextWindow)
	if match.windowTerms > 0 {
		a, b := originalSpan(body, lower, match.start, match.end)
		a = textunit.Start(body, a, min(80, contextWindow-textunit.Len(body[a:b])))
		start, end = a, textunit.End(body, a, contextWindow)
	}
	return strings.TrimSpace(body[start:end])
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

// An imported tool result can have no query words of its own: a command's JSON
// receipt or error still answers a query phrased using the adjacent explanation.
// Use the linked call and immediately following interpretation as search context,
// but always show a contiguous excerpt of the original result itself.
func searchEvidence(ctx context.Context, reader searchReader, session, query string, now int64, includeJev bool, omit []string) (evidenceIndex, error) {
	terms := evidenceTerms(query)
	index := evidenceIndex{keys: make(map[string][sha256.Size]byte)}
	if len(terms) == 0 {
		return index, nil
	}
	byContent := make(map[[sha256.Size]byte]evidenceHit)
	type result struct{ ref, kind, body, title string }
	add := func(r result, call, interpretation uint32, jev, projection bool) {
		if r.body == "" {
			return
		}
		key := sha256.Sum256([]byte(r.body))
		index.keys[r.ref] = key
		if projection {
			if hit, ok := byContent[key]; ok && (!hit.projection || jev && !hit.jev) {
				hit.Ref, hit.Kind, hit.title, hit.jev, hit.projection = r.ref, r.kind, r.title, jev, true
				byContent[key] = hit
			}
			return
		}
		lower := contextLower(r.body)
		body := evidenceCoverage(lower, terms)
		coverage := bits.OnesCount32(body | call | interpretation)
		// A loose call match cannot by itself make unrelated output evidence.
		if coverage < max(1, len(terms)-1) || body == 0 && bits.OnesCount32(interpretation) < len(terms) {
			return
		}
		match := matchEvidence(lower, terms, body)
		contextTerms := bits.OnesCount32(interpretation)
		contextMatch := len(terms) >= 3 && contextTerms >= len(terms)-1 && interpretation&^(body|call) != 0
		hit := evidenceHit{Hit: Hit{Ref: r.ref, Kind: r.kind, Snippet: evidenceSnippet(r.body, lower, match), ContextMatch: contextMatch},
			title: r.title, coverage: coverage, context: contextTerms, body: bits.OnesCount32(body),
			windowTerms: match.windowTerms, span: match.end - match.start, jev: jev}
		if previous, ok := byContent[key]; !ok || evidenceOrder(hit, previous) < 0 {
			byContent[key] = hit
		}
	}

	rows, err := reader.QueryContext(ctx, importedEvidence, session, now)
	if err != nil {
		return index, err
	}
	var pending result
	var pendingWire sql.NullInt64
	var call uint32
	calls := make(map[string]uint32)
	for rows.Next() {
		var ref, kind, role, name, id, body string
		var wire sql.NullInt64
		if err := rows.Scan(&ref, &kind, &role, &wire, &name, &id, &body); err != nil {
			rows.Close()
			return index, err
		}
		if pending.ref != "" {
			var interpretation uint32
			adjacent := !pendingWire.Valid || !wire.Valid || wire.Int64 == pendingWire.Int64+1
			if adjacent && role == "assistant" && (kind == "text" || kind == "reasoning") {
				interpretation = evidenceCoverage(contextLower(body), terms)
			}
			add(pending, call, interpretation, false, false)
			pending = result{}
		}
		switch kind {
		case "tool-call":
			if id != "" {
				calls[id] = evidenceCoverage(contextLower(body), terms)
			}
		case "tool-result":
			call = calls[id]
			delete(calls, id)
			if role == "tool" && !archiveReadback(name) {
				pending = result{ref, "bili-message-record", body, name}
				pendingWire = wire
			} else {
				index.keys[ref] = sha256.Sum256([]byte(body))
			}
		}
	}
	add(pending, call, 0, false, false)
	rows.Close()
	if err := rows.Err(); err != nil {
		return index, err
	}

	rows, err = reader.QueryContext(ctx, standaloneEvidence, session, now)
	if err != nil {
		return index, err
	}
	defer rows.Close()
	for rows.Next() {
		var r result
		var jev bool
		if err := rows.Scan(&r.ref, &r.kind, &r.body, &r.title, &jev); err != nil {
			return index, err
		}
		switch r.kind {
		case "bili-message", "bili-ccr":
			if r.kind == "bili-message" || includeJev {
				add(r, 0, 0, r.kind == "bili-ccr", true)
			}
		case "tool_parts":
			r.body, err = evidenceToolText(r.body)
			if err != nil {
				continue
			}
			fallthrough
		default:
			if includeJev || !jev {
				key := sha256.Sum256([]byte(r.body))
				if _, hasContext := byContent[key]; hasContext || archiveReadback(r.title) || searchResultJSON(r.body) {
					index.keys[r.ref] = key
					continue
				}
				add(r, evidenceCoverage(contextLower(r.title), terms), 0, jev, false)
			}
		}
	}
	seen := newEvidenceSeen(index)
	for _, ref := range omit {
		seen.add(ref, "")
	}
	for key, hit := range byContent {
		if !seen.content[key] && !seen.refs[hit.Ref] {
			index.hits = append(index.hits, hit)
		}
	}
	slices.SortFunc(index.hits, func(a, b evidenceHit) int {
		return cmp.Or(evidenceOrder(a, b), cmp.Compare(a.Ref, b.Ref))
	})
	return index, rows.Err()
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
