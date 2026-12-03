package archive

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"foldport/internal/textunit"
)

var acpTag = regexp.MustCompile(`<acp\s[^>]*>([^<]*)</acp>`)

const contextSummaries = `SELECT e.ref,e.body,coalesce(json_extract(m.body,'$.topic'),''),coalesce(o.ref,'')
FROM archive_entries e
LEFT JOIN archive_entries m ON m.session=e.session AND m.ref=e.ref||':metadata' AND m.kind='bili-block-record'
LEFT JOIN archive_entries o ON o.session=e.session AND o.ref=e.ref||':full' AND o.kind IN ('bili-original','bili-reconstructed') AND (o.expires IS NULL OR o.expires>?2)
WHERE e.session=?1 AND e.kind='bili-summary' AND (e.expires IS NULL OR e.expires>?2) ORDER BY e.id`

const nativeSummaries = `SELECT e.ref,s.summary,s.topic,e.ref FROM history_summaries s
JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref AND e.kind='history_block'
WHERE s.session=?1 AND (e.expires IS NULL OR e.expires>?2) ORDER BY s.rowid`

const importedJev = `SELECT e.ref,e.body,coalesce(t.body,'tool'),'bili-ccr' FROM archive_entries e
LEFT JOIN archive_entries t ON t.session=e.session AND t.ref=e.ref||':ccr-title' AND t.kind='bili-ccr-title'
WHERE e.session=?1 AND e.kind='bili-ccr' AND e.ref GLOB 'm[0-9]*' AND substr(e.ref,2) NOT GLOB '*[^0-9]*'
AND (e.expires IS NULL OR e.expires>?2) ORDER BY e.id`

const nativeJev = `SELECT e.ref,e.body,j.title,e.kind FROM jev_search_originals j
JOIN archive_entries e ON e.session=j.session AND e.ref=j.ref
WHERE j.session=?1 AND (e.expires IS NULL OR e.expires>?2) ORDER BY j.rowid`

const contextOriginals = `SELECT e.ref,e.body,b.ref,e.kind FROM archive_entries e
JOIN archive_entries b ON b.session=e.session AND b.ref=substr(e.ref,1,length(e.ref)-5) AND b.kind='bili-summary'
WHERE e.session=?1 AND e.kind IN ('bili-original','bili-reconstructed') AND e.ref GLOB 'b[0-9]*:full'
AND (e.expires IS NULL OR e.expires>?2) AND (b.expires IS NULL OR b.expires>?2) ORDER BY e.id`

const nativeOriginals = `SELECT ref,body,ref,kind FROM archive_entries WHERE session=?1 AND kind='history_block' AND (expires IS NULL OR expires>?2) ORDER BY id`

// A native snapshot is an ordered wire array. Search model-visible content,
// including original arguments, without indexing JSON envelope field names.
func visibleHistory(body string) (string, error) {
	type item struct {
		Content, Output, Input json.RawMessage
		Arguments              string
		Name                   string
	}
	var items []item
	if err := json.Unmarshal([]byte(body), &items); err != nil {
		return "", err
	}
	var b strings.Builder
	add := func(s string) {
		if s != "" {
			if b.Len() != 0 {
				b.WriteByte('\n')
			}
			b.WriteString(s)
		}
	}
	for _, it := range items {
		add(it.Name)
		add(it.Arguments)
		for _, raw := range []json.RawMessage{it.Content, it.Output, it.Input} {
			if len(raw) == 0 {
				continue
			}
			var text string
			if raw[0] == '"' && json.Unmarshal(raw, &text) == nil {
				add(text)
				continue
			}
			var parts []struct{ Text string }
			if raw[0] == '[' && json.Unmarshal(raw, &parts) == nil {
				for _, p := range parts {
					add(p.Text)
				}
			}
		}
	}
	return b.String(), nil
}

// SearchContext uses one deferred read snapshot. The writer DSN selects
// BEGIN IMMEDIATE, so using db.BeginTx for this scan would reserve a write lock.
func (s *Store) SearchContext(ctx context.Context, session, query string, limit int, includeJev bool) ([]ContextHit, error) {
	if session == "" || query == "" {
		return nil, errors.New("search_context requires a session and a query")
	}
	if limit < 1 {
		limit = 5
	}
	q, err := newContextQuery(query, includeJev)
	if err != nil {
		return nil, err
	}
	hits := []ContextHit{}
	if len(q.terms) == 0 {
		return hits, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return nil, err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	now := time.Now().UnixMicro()
	evidence, err := searchEvidence(ctx, conn, session, query, now, includeJev, nil)
	if err != nil {
		return nil, err
	}
	seen := newEvidenceSeen(evidence)
	for _, item := range evidence.hits[:min(limit, len(evidence.hits))] {
		source := "original"
		if item.jev {
			source = "jev"
		}
		hits = append(hits, ContextHit{Ref: item.Ref, Source: source, Title: textunit.Prefix(item.title, contextWindow), Snippet: item.Snippet, Tool: "foldport_retrieve", ContextMatch: item.ContextMatch})
		seen.add(item.Ref, item.Kind)
	}
	if len(hits) == limit {
		return hits, nil
	}
	scan := func(statement string, visit func(string, string, string, string) error) error {
		rows, err := conn.QueryContext(ctx, statement, session, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref, body, attr, extra string
			if err := rows.Scan(&ref, &body, &attr, &extra); err != nil {
				return err
			}
			if err := visit(ref, body, attr, extra); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	var docs []*contextDoc
	counts := make(map[string]int)
	for _, statement := range []string{contextSummaries, nativeSummaries} {
		err = scan(statement, func(ref, summary, title, original string) error {
			txt := title + " " + summary
			lower := contextLower(txt)
			for _, t := range q.terms {
				if strings.Contains(lower, t) {
					counts[t]++
				}
			}
			docs = append(docs, &contextDoc{block: ref, text: txt, hit: ContextHit{Ref: ref, Source: "summary", Title: title, Snippet: summary, Tool: "foldport_retrieve", OriginalRef: original}})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	blockCount := len(docs)
	if includeJev && len(q.tokens) > 0 {
		for _, statement := range []string{importedJev, nativeJev} {
			err = scan(statement, func(ref, body, title, kind string) error {
				if kind == "tool_parts" {
					var err error
					body, err = evidenceToolText(body)
					if err != nil {
						return err
					}
				}
				title = textunit.Prefix(title, contextWindow)
				text := q.archiveText(body, title)
				docs = append(docs, &contextDoc{text: text, hit: ContextHit{Ref: ref, Source: "jev", Title: title, Tool: "foldport_retrieve", Snippet: q.preview(body)}})
				return nil
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				docs = docs[:blockCount]
				break
			}
		}
	}
	ranked, err := q.rank(docs, len(docs) > blockCount)
	if err != nil {
		return nil, err
	}
	shown := make(map[string]bool)
	for _, d := range ranked {
		hit := d.hit
		if !seen.add(hit.Ref, "") {
			continue
		}
		if hit.Source == "summary" {
			hit.Snippet = q.summarySnippet(hit.Snippet, counts)
			shown[d.block] = true
			if hit.OriginalRef == "" {
				hit.Source = "summary_only"
			}
		} else {
			hit.Snippet = strings.Join(strings.Fields(hit.Snippet), " ")
		}
		hits = append(hits, hit)
		if len(hits) == limit {
			return hits, nil
		}
	}
	var originals []contextDoc
	for _, statement := range []string{contextOriginals, nativeOriginals} {
		err = scan(statement, func(ref, body, block, kind string) error {
			if shown[block] {
				return nil
			}
			if kind == "history_block" {
				var err error
				body, err = visibleHistory(body)
				if err != nil {
					return err
				}
			} else if strings.Contains(body, "<acp ") {
				body = acpTag.ReplaceAllString(body, "$1")
			}
			score := q.occurrences(contextLower(body))
			if score > 0 {
				originals = append(originals, contextDoc{literal: score, hit: ContextHit{Ref: ref, Source: "original", Title: block, Tool: "foldport_retrieve", Snippet: q.preview(body)}})
			}
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			break
		}
	}
	slices.SortStableFunc(originals, func(a, b contextDoc) int { return cmp.Compare(b.literal, a.literal) })
	for _, d := range originals {
		if seen.add(d.hit.Ref, "") {
			hits = append(hits, d.hit)
		}
		if len(hits) == limit {
			break
		}
	}
	return hits, nil
}
