package archive

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"foldport/internal/textunit"
)

func TestSearchReturnsSourceReceiptsAndSummaryAvailability(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const session = "evidence"
	put := func(ref, kind, body string, expires any) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body,expires) VALUES (?,?,?,?,?)`, session, ref, kind, body, expires); err != nil {
			t.Fatal(err)
		}
	}
	message := func(ref, role, kind, tool, call, text string, wire int) {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"role": role, "contentType": kind, "toolName": tool, "wireIndex": wire, "text": text,
			"rawResponsesItem": map[string]string{"call_id": call},
		})
		if err != nil {
			t.Fatal(err)
		}
		put(ref, "bili-message-record", string(data), nil)
	}
	const query = ".24 toolkit 5.7 8B OOM"
	const receipt = "RuntimeError: device out of memory while loading weights"
	message("bili:message:1", "assistant", "tool-call", "bash", "call-a", "start 8B on .24", 1)
	message("bili:message:2", "tool", "tool-result", "bash", "call-a", receipt, 2)
	message("bili:message:3", "assistant", "text", "", "", ".24 toolkit 5.7 8B trial closed with OOM", 3)
	message("bili:message:4", "tool", "tool-result", "search_context", "call-b", query+" context search returned b12", 4)
	put("m00001", "bili-message", receipt, nil)
	put("m00002", "bili-ccr", receipt, nil)
	put("m00002:ccr-title", "bili-ccr-title", "bash", nil)
	put("b12", "bili-summary", query+" expired snapshot", nil)
	put("b12:full", "bili-original", query+" original expired", time.Now().Add(-time.Hour).UnixMicro())
	put("b13", "bili-summary", query+" available snapshot", nil)
	put("b13:full", "bili-original", query+" original available", nil)
	put("b13:metadata", "bili-block-record", `{"topic":".24 toolkit 5.7 8B OOM"}`, nil)

	check := func(name string, hits []ContextHit, wantRef string) {
		t.Helper()
		if len(hits) == 0 || hits[0].Ref != wantRef || hits[0].Snippet != receipt {
			t.Fatalf("%s placed non-source evidence ahead of %s: %+v", name, wantRef, hits)
		}
		seen := make(map[string]ContextHit)
		for _, hit := range hits {
			if _, ok := seen[hit.Ref]; ok {
				t.Fatalf("%s returned %s twice", name, hit.Ref)
			}
			seen[hit.Ref] = hit
			if hit.Ref != wantRef && (hit.Ref == "bili:message:2" || hit.Ref == "m00001" || hit.Ref == "m00002" || hit.Snippet == receipt) {
				t.Fatalf("%s returned another representation of %s: %+v", name, wantRef, hit)
			}
		}
		if hit := seen["b12"]; hit.Source != "summary_only" || hit.OriginalRef != "" {
			t.Fatalf("%s did not identify the expired original: %+v", name, hit)
		}
		if summary, original := seen["b13"], seen["b13:full"]; (summary.Ref == "") == (original.Ref == "") {
			t.Fatalf("%s failed to show one representation of b13: %+v, %+v", name, summary, original)
		} else if summary.Ref != "" && (summary.Source != "summary" || summary.OriginalRef != "b13:full") {
			t.Fatalf("%s did not expose the live original ref: %+v", name, summary)
		}
		entry, err := store.Get(ctx, session, hits[0].Ref)
		if err != nil || !strings.Contains(entry.Text, receipt) {
			t.Fatalf("%s returned an irretrievable receipt: %+v, %v", name, entry, err)
		}
	}
	for _, gate := range []bool{false, true} {
		hits, err := store.SearchContext(ctx, session, query, 10, gate)
		if err != nil {
			t.Fatal(err)
		}
		want := "m00001"
		if gate {
			want = "m00002"
		}
		check("search_context", hits, want)
	}
	raw, err := store.Search(ctx, session, query, 10)
	if err != nil {
		t.Fatal(err)
	}
	hits := make([]ContextHit, 0, len(raw))
	for _, hit := range raw {
		hits = append(hits, ContextHit{Ref: hit.Ref, Source: hit.Source, OriginalRef: hit.OriginalRef, Snippet: hit.Snippet})
	}
	check("foldport_search", hits, "m00002")
	summaries, err := store.Search(ctx, session, "available snapshot", 1)
	if err != nil || len(summaries) != 1 || summaries[0].Ref != "b13" || summaries[0].OriginalRef != "b13:full" {
		t.Fatalf("foldport_search summary lost its original ref: %+v, %v", summaries, err)
	}
	requests := []SearchQuery{
		{Text: query, Limit: 10},
		{Text: "available snapshot", Limit: 1},
		{Text: `"original available"`, Limit: 2},
		{Text: "nomatch987", Limit: 1},
		{Text: " "},
	}
	batch, err := store.SearchBatch(ctx, session, requests)
	if err != nil || len(batch) != len(requests) {
		t.Fatalf("batch search failed: %+v, %v", batch, err)
	}
	for i, req := range requests {
		want, err := store.Search(ctx, session, req.Text, req.Limit)
		if (err == nil) != (batch[i].Err == nil) || !slices.Equal(batch[i].Hits, want) {
			t.Errorf("batch item %q = %+v, want %+v, %v", req.Text, batch[i], want, err)
		}
	}
}

func TestQuotedArchivePathFindsOriginalsAndSummaryOnly(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const session = "quoted-path"
	const path = "/api/datasources/proxy/274/_msearch"
	const missingOriginal = "/api/datasources/proxy/275/_msearch"
	const handoffPath = "/api/datasources/proxy/276/_msearch"
	for _, row := range []struct{ owner, ref, kind, body string }{
		{session, "fp_folded", "history_block", `[{"type":"function_call","name":"bash","arguments":"{\"command\":\"query ` + path + `\"}"}]`},
		{session, "fp_call", "tool_call", `{"command":"query ` + path + `"}`},
		{session, "b12", "bili-summary", "Use " + missingOriginal},
		{session, "b12:full", "bili-original", "Old request to " + missingOriginal},
		{session, "fp_handoff", "user", ompSummaryPrefix + "\n<handoff>Last query used " + handoffPath + "</handoff>"},
		{session, "fp_unrelated", "tool_call", `{"command":"query /api/datasources/proxy/46/_msearch"}`},
		{"another-session", "fp_other", "tool_call", "query /api/datasources/proxy/111/_msearch"},
	} {
		var expires any
		if row.ref == "b12:full" {
			expires = time.Now().Add(-time.Hour).UnixMicro()
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body,expires) VALUES (?,?,?,?,?)`, row.owner, row.ref, row.kind, row.body, expires); err != nil {
			t.Fatal(err)
		}
	}
	quoted := func(text string) string { return `"` + text + `"` }
	hits, err := store.Search(ctx, session, quoted(path), 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("quoted path returned %+v, %v", hits, err)
	}
	for _, hit := range hits {
		page, err := store.ReadPage(ctx, session, hit.Ref, 0, 4096)
		if err != nil || !strings.Contains(page.Text, path) || !strings.Contains(hit.Snippet, path) {
			t.Fatalf("search hit cannot retrieve original path: %+v, %v", hit, err)
		}
	}
	hits, err = store.Search(ctx, session, quoted(missingOriginal), 10)
	if err != nil || len(hits) != 1 || hits[0].Ref != "b12" || hits[0].Source != "summary_only" || hits[0].OriginalRef != "" {
		t.Fatalf("expired original was not identified: %+v, %v", hits, err)
	}
	hits, err = store.Search(ctx, session, quoted(handoffPath), 10)
	if err != nil || len(hits) != 1 || hits[0].Ref != "fp_handoff" || hits[0].Source != "summary_only" || hits[0].OriginalRef != "" {
		t.Fatalf("OMP compaction handoff was not identified as summary-only: %+v, %v", hits, err)
	}
	hits, err = store.Search(ctx, session, quoted("/api/datasources/proxy/111/_msearch"), 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("unmatched or cross-session path returned %+v, %v", hits, err)
	}
}

func TestContextExcerptsPreferClusterOverIsolatedFirstHits(t *testing.T) {
	q, err := newContextQuery("node 节点 node 延迟", true)
	if err != nil {
		t.Fatal(err)
	}
	gap := strings.Repeat("空𐀀", 180)
	const cluster = "Node 节点 延迟=42ms"
	body := "İK node" + gap + "节点" + gap + "延迟" + gap + cluster + gap + strings.Repeat("node ", 1000)
	preview := q.preview(body)
	if !utf8.ValidString(preview) || textunit.Len(preview) > contextWindow+2 || !strings.Contains(preview, cluster) {
		t.Fatalf("preview missed the closest terms: %q", preview)
	}
	summary := q.summarySnippet(body, map[string]int{"node": 5, "节点": 3, "延迟": 1})
	if !utf8.ValidString(summary) || !strings.Contains(summary, "Node 节点 【延迟】=42ms") {
		t.Fatalf("summary failed to highlight the rare term in context: %q", summary)
	}
	indexed := q.archiveText(body, "title")
	if !strings.Contains(indexed, cluster) || !strings.HasSuffix(indexed, "\ntitle") || textunit.Len(indexed) > contextWindow+len("\ntitle") {
		t.Fatalf("ranking excerpt split the matching cluster: %q", indexed)
	}
}

func TestFrequentEvidenceSearchKeepsLiteralOffsets(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const receipt = "GPU 节点 out of memory"
	noise := strings.Repeat("gpu ", 4096)
	prefix := "İK\n" + noise + "\n"
	for _, row := range []struct{ session, ref, body string }{
		{"main", "fp_log", prefix + receipt + "\n" + noise},
		{"branch", "fp_private", receipt},
	} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO archive_entries(session,ref,kind,body) VALUES (?,?,'tool_output',?)`, row.session, row.ref, row.body); err != nil {
			t.Fatal(err)
		}
	}
	queries := []SearchQuery{{Text: "gpu gpu 节点 OOM"}, {Text: `"GPU 节点 out of memory"`}}
	batch, err := store.SearchBatch(ctx, "main", queries)
	if err != nil || len(batch) != len(queries) {
		t.Fatalf("batch: %+v, %v", batch, err)
	}
	for i, query := range queries {
		hits, err := store.Search(ctx, "main", query.Text, 5)
		if err != nil || batch[i].Err != nil || !slices.Equal(hits, batch[i].Hits) || len(hits) != 1 || hits[0].Ref != "fp_log" || !strings.Contains(hits[0].Snippet, receipt) || !utf8.ValidString(hits[0].Snippet) || textunit.Len(hits[0].Snippet) > contextWindow {
			t.Fatalf("%q: batch %+v, single %+v, %v", query.Text, batch[i], hits, err)
		}
	}
	refs, err := store.SearchRef(ctx, "main", "fp_log", queries[1].Text, 1)
	if err != nil || len(refs) != 1 || refs[0].Offset != len(prefix) || refs[0].Line != 3 {
		t.Fatalf("literal source location: %+v, %v", refs, err)
	}
}

func TestEvidenceWindowCoverageAndTies(t *testing.T) {
	gap := strings.Repeat("-", contextWindow)
	inside := "甲" + strings.Repeat("𐀀", 84) + "乙"
	outside := "甲" + strings.Repeat("𐀀", 84) + "中乙"
	for _, tc := range []struct {
		query, body, want string
		count             int
	}{
		{"oom node", "out of memory oom" + gap + "node oom", "node oom", 2},
		{"oom node", "out of memory oom" + gap + "node", "oom", 1},
		{"id id job", "id____job" + gap + "job id" + gap + "id job", "job id", 2},
		{"abc bc c", "abc", "abc", 3},
		{"甲 乙", inside, inside, 2},
		{"甲 乙", outside, "甲", 1},
	} {
		terms := evidenceTerms(tc.query)
		m := matchEvidence(tc.body, terms, evidenceCoverage(tc.body, terms))
		if got := tc.body[m.start:m.end]; m.windowTerms != tc.count || got != tc.want {
			t.Errorf("%q: %d terms in %q, want %d in %q", tc.query, m.windowTerms, got, tc.count, tc.want)
		}
	}
}

func TestContextExcerptsKeepScatteredTerms(t *testing.T) {
	q, err := newContextQuery("document x result", true)
	if err != nil {
		t.Fatal(err)
	}
	gap := strings.Repeat(" ", contextWindow+1)
	body := "x" + gap + "result" + gap + "document"
	if got := q.preview(body); !strings.Contains(got, "document") {
		t.Errorf("isolated match lost query priority: %q", got)
	}
	if got := q.summarySnippet(body, map[string]int{"document": 2, "x": 5, "result": 1}); !strings.Contains(got, "【result】") {
		t.Errorf("isolated match lost rarity: %q", got)
	}
	if got := q.archiveText(body+" x", "title"); !strings.Contains(got, "result") || !strings.Contains(got, "document x") {
		t.Errorf("cluster hid a distant term from ranking: %q", got)
	}
}

func BenchmarkMatchEvidence(b *testing.B) {
	for _, n := range []int{128, 8192} {
		noise := strings.Repeat("gpu ", n)
		body := noise + "节点 out of memory " + noise
		terms := evidenceTerms("gpu gpu 节点 OOM")
		mask := evidenceCoverage(body, terms)
		b.Run(strconv.Itoa(2*n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for range b.N {
				if matchEvidence(body, terms, mask).windowTerms != 3 {
					b.Fatal("missed cluster")
				}
			}
		})
	}
}
