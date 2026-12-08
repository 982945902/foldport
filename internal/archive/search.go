package archive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// The external-content index keeps a single copy of each original. FTS4 needs
// the old body to remove its postings, so deletes and edits remove them BEFORE
// the content row changes. Retention-only updates never touch the index.
const searchableKind = `kind NOT IN ('history_block', 'fold')`

// OMP archives its compaction handoff as user text without a linked original ref.
const ompSummaryPrefix = `Context replaced. The <handoff> below is a handoff document a prior instance of you wrote from the full conversation.`

func initializeSearch(tx *sql.Tx) error {
	var installed bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='archive_words')`).Scan(&installed); err != nil || installed {
		return err
	}
	_, err := tx.Exec(`
CREATE VIRTUAL TABLE archive_words USING fts4(body, content='archive_entries', tokenize=simple);
CREATE TRIGGER archive_words_insert AFTER INSERT ON archive_entries WHEN new.` + searchableKind + ` BEGIN
    INSERT INTO archive_words(docid, body) VALUES (new.id, new.body);
END;
CREATE TRIGGER archive_words_delete BEFORE DELETE ON archive_entries WHEN old.` + searchableKind + ` BEGIN
    DELETE FROM archive_words WHERE docid=old.id;
END;
CREATE TRIGGER archive_words_before_update BEFORE UPDATE OF id, kind, body ON archive_entries WHEN old.` + searchableKind + ` BEGIN
    DELETE FROM archive_words WHERE docid=old.id;
END;
CREATE TRIGGER archive_words_after_update AFTER UPDATE OF id, kind, body ON archive_entries WHEN new.` + searchableKind + ` BEGIN
    INSERT INTO archive_words(docid, body) VALUES (new.id, new.body);
END;
INSERT INTO archive_words(docid, body) SELECT id, body FROM archive_entries WHERE ` + searchableKind)
	return err
}

// The simple tokenizer treats ASCII letters, digits and all non-ASCII bytes
// as token characters. For a literal with punctuation, an ASCII word after
// a known delimiter gives us a safe index lookup even inside an identifier.
// Without such an anchor (e.g. Chinese substrings or "::") use literal SQL.
func searchAnchor(term string) any {
	if strings.IndexByte(term, 0) >= 0 {
		return nil
	}
	word := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
	}
	var best string
	var prefix bool
	for i := 0; i < len(term); {
		if !word(term[i]) {
			i++
			continue
		}
		start := i
		for i < len(term) && word(term[i]) {
			i++
		}
		if start == 0 && i == len(term) {
			return strings.ToLower(term)
		}
		if start > 0 && term[start-1] < 128 && i-start > len(best) {
			best = term[start:i]
			prefix = i == len(term) || term[i] >= 128
		}
	}
	if best == "" {
		return nil
	}
	anchor := strings.ToLower(best)
	if prefix {
		anchor += "*"
	}
	return anchor
}

// Search returns live session entries ranked by matched terms and lexical relevance.
func (s *Store) Search(ctx context.Context, session, query string, limit int) ([]Hit, error) {
	return s.SearchOmitting(ctx, session, query, limit, nil)
}

const MaxSearchBatchItems = 8

type SearchQuery struct {
	Text  string
	Limit int
}

type SearchResult struct {
	Hits []Hit
	Err  error
}

// SearchBatch shares one read snapshot and evidence scan across its queries.
// Exact phrases and any needed FTS backfill are still ranked independently.
func (s *Store) SearchBatch(ctx context.Context, session string, queries []SearchQuery) ([]SearchResult, error) {
	if len(queries) == 0 || len(queries) > MaxSearchBatchItems {
		return nil, errors.New("archive search batch requires 1 to 8 queries")
	}
	if len(queries) == 1 {
		q := queries[0]
		hits, err := s.Search(ctx, session, q.Text, q.Limit)
		return []SearchResult{{Hits: hits, Err: err}}, ctx.Err()
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return nil, err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	now := time.Now().UnixMicro()
	var shared [MaxSearchBatchItems]evidenceQuery
	var ordinals [MaxSearchBatchItems]int
	var evidence [MaxSearchBatchItems]evidenceIndex
	var evidenceFor [MaxSearchBatchItems]*evidenceIndex
	n := 0
	for i, q := range queries {
		if _, exact := searchPhrase(q.Text); exact {
			continue
		}
		terms := evidenceTerms(q.Text)
		if len(terms) == 0 || len(strings.Fields(q.Text)) > 32 {
			continue
		}
		shared[n].terms, ordinals[n] = terms, i
		evidenceFor[i] = &evidence[n]
		n++
	}
	if n != 0 {
		err = scanEvidence(ctx, conn, session, now, true, nil, shared[:n], evidence[:n])
	}
	results := make([]SearchResult, len(queries))
	if err != nil {
		for _, i := range ordinals[:n] {
			results[i].Err = err
		}
	}
	for i, q := range queries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if results[i].Err == nil {
			results[i].Hits, results[i].Err = searchArchive(ctx, conn, session, q.Text, q.Limit, nil, now, evidenceFor[i])
		}
	}
	return results, ctx.Err()
}

// SearchOmitting excludes refs before ranking, so a caller can search earlier
// messages without spending a result slot on the question it just archived.
func (s *Store) SearchOmitting(ctx context.Context, session, query string, limit int, omit []string) ([]Hit, error) {
	now := time.Now().UnixMicro()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return nil, err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	return searchArchive(ctx, conn, session, query, limit, omit, now, nil)
}

func searchArchive(ctx context.Context, reader searchReader, session, query string, limit int, omit []string, now int64, shared *evidenceIndex) ([]Hit, error) {
	terms := strings.Fields(query)
	phrase, exact := searchPhrase(query)
	if exact {
		terms = []string{phrase}
	}
	if len(terms) == 0 || len(terms) > 32 {
		return nil, errors.New("archive search requires 1 to 32 terms")
	}
	if limit <= 0 {
		limit = 10
	} else if limit > 100 {
		limit = 100
	}
	args := make([]any, 0, 2*len(terms)+len(omit)+4)
	for _, term := range terms {
		args = append(args, term, searchAnchor(term))
	}
	var evidence evidenceIndex
	if shared != nil {
		evidence = *shared
	} else if !exact {
		var err error
		evidence, err = searchEvidence(ctx, reader, session, query, now, true, omit)
		if err != nil {
			return nil, err
		}
	}
	args = append(args, session, now)
	var exclusion string
	if len(omit) > 0 {
		exclusion = " AND ref NOT IN (?" + strings.Repeat(",?", len(omit)-1) + ")"
		for _, ref := range omit {
			args = append(args, ref)
		}
	}
	args = append(args, strings.Join(terms, " "), now)
	kinds, unindexed, priority := searchableKind, "", ""
	if exact {
		// Folded originals are intentionally outside the FTS index.
		kinds = `kind<>'fold'`
		unindexed = ` OR v.kind='history_block'`
		priority = `CASE WHEN kind IN ('tool', 'tool_call', 'tool_output', 'tool_parts', 'history_block') THEN 0 WHEN source='' THEN 1 ELSE 2 END, `
	}

	// An indexed anchor is only a candidate: verify the entire literal against
	// its original spelling and punctuation. Keep only row IDs, needles and
	// positions while counting document frequency within the live session.
	q := `WITH terms AS (
    SELECT DISTINCT lower(column1) AS needle, column2 AS anchor FROM (VALUES (?,?)` + strings.Repeat(",(?,?)", len(terms)-1) + `)
), visible AS NOT MATERIALIZED (
    SELECT id, body, kind FROM archive_entries WHERE session=? AND (expires IS NULL OR expires>?) AND ` + kinds + `
    AND kind NOT IN ('bili-block-members','bili-block-record','bili-ccr-title','bili-media-links')` + exclusion + `
), positions(id, needle, pos) AS MATERIALIZED (
    SELECT v.id, t.needle, instr(lower(v.body), t.needle)
    FROM terms t CROSS JOIN archive_words w CROSS JOIN visible v
    WHERE t.anchor IS NOT NULL AND w.body MATCH t.anchor AND v.id=w.docid
    UNION ALL
    SELECT v.id, t.needle, instr(lower(v.body), t.needle)
    FROM terms t CROSS JOIN visible v WHERE t.anchor IS NULL` + unindexed + `
), matches AS (
    SELECT id, pos, count(*) OVER (PARTITION BY needle) AS frequency FROM positions WHERE pos>0
), scores AS (
    SELECT id, count(*) AS coverage, sum(1.0/frequency) AS rarity,
           min(pos) AS first_pos, max(pos)-min(pos) AS spread FROM matches GROUP BY id
), candidates AS (
    SELECT e.ref, e.kind, e.body, s.*,
           coalesce(o.ref,'') AS original_ref,
           CASE WHEN e.kind='user' AND instr(e.body, '` + ompSummaryPrefix + `')=1 THEN 'summary_only'
                WHEN e.kind<>'bili-summary' THEN '' WHEN o.ref IS NULL THEN 'summary_only' ELSE 'summary' END AS source,
           CASE WHEN coverage>1 THEN instr(lower(e.body), lower(?)) ELSE 0 END AS phrase_pos
    FROM scores s JOIN archive_entries e ON e.id=s.id
    LEFT JOIN archive_entries o ON e.kind='bili-summary' AND o.session=e.session AND o.ref=e.ref||':full'
    AND o.kind IN ('bili-original','bili-reconstructed') AND (o.expires IS NULL OR o.expires>?)
)
SELECT ref, kind, source, original_ref, substr(body, max(1, coalesce(nullif(phrase_pos, 0), first_pos)-48), 192)
FROM candidates ORDER BY ` + priority + `coverage DESC, (phrase_pos>0) DESC, rarity DESC, spread, length(CAST(body AS BLOB)), id DESC`
	hits := make([]Hit, 0, limit)
	seen := newEvidenceSeen(evidence)
	for _, ref := range omit {
		seen.add(ref, "")
	}
	for _, item := range evidence.hits[:min(limit, len(evidence.hits))] {
		hits = append(hits, item.Hit)
		seen.add(item.Ref, item.Kind)
	}
	if len(hits) == limit {
		return hits, nil
	}
	rows, err := reader.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for len(hits) < limit && rows.Next() {
		var hit Hit
		if err := rows.Scan(&hit.Ref, &hit.Kind, &hit.Source, &hit.OriginalRef, &hit.Snippet); err != nil {
			return nil, err
		}
		if seen.add(hit.Ref, hit.Kind) {
			hits = append(hits, hit)
		}
	}
	return hits, rows.Err()
}
