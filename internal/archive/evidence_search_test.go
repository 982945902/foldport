package archive

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
