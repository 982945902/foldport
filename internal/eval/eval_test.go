package eval

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestEvaluateEndToEndAttributionAndStore(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	groupDir := filepath.Join(stateDir, "groups", "work")
	ompSessDir := filepath.Join(tmp, "omp", "sessions", "proj")
	if err := os.MkdirAll(groupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ompSessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 12, 7, 18, 0, 0, 0, loc)
	now := base.Add(2 * time.Hour)

	// 1. Seed prompt-metrics.sqlite
	seedSQLite(t, filepath.Join(stateDir, "prompt-metrics.sqlite"), `
		CREATE TABLE prompt_metrics (storage_group TEXT, session TEXT, first_at TEXT, latest_at TEXT, requests INTEGER, total_saved_tokens INTEGER, snapshot BLOB);
		CREATE TABLE prompt_savings (storage_group TEXT, session TEXT, first_saved_tokens INTEGER, replay_saved_tokens INTEGER);
		INSERT INTO prompt_metrics VALUES ('work', 'sess-alpha', '2026-12-07T10:00:00Z', '2026-12-07T11:30:00Z', 42, 120000, '{"model":"auto/gpt-6.2-sol","window":500000,"sentTokens":350000}');
		INSERT INTO prompt_savings VALUES ('work', 'sess-alpha', 20000, 100000);
	`)

	// 2. Seed archive.sqlite
	seedSQLite(t, filepath.Join(groupDir, "archive.sqlite"), `
		CREATE TABLE jev_views (session TEXT, call_id TEXT, proof TEXT, ref TEXT, expires INTEGER);
		CREATE TABLE history_summaries (session TEXT, ref TEXT, topic TEXT, summary TEXT, start_ref TEXT, end_ref TEXT);
		CREATE TABLE history_pending_folds (session TEXT, start_ref TEXT, end_ref TEXT, submitted_at INTEGER);
		CREATE TABLE history_offer_notices (session TEXT, profile TEXT, body BLOB, expires INTEGER);
		INSERT INTO jev_views VALUES ('sess-alpha', 'c1', 'abc.eval2', 'fp_1', NULL);
		INSERT INTO jev_views VALUES ('sess-alpha', 'c2', 'def.eval1', 'fp_2', NULL);
		INSERT INTO jev_views VALUES ('sess-alpha', 'c3', 'ghi', 'FULL', NULL);
		INSERT INTO jev_views VALUES ('sess-alpha', 'c4', 'jkl', 'fp_3', NULL);
		INSERT INTO history_summaries VALUES ('sess-alpha', 'fp_s1', 'topic', 'sum', 'm1', 'm2');
		INSERT INTO history_pending_folds VALUES ('sess-alpha', 'm3', 'm4', 1);
		INSERT INTO history_offer_notices VALUES ('sess-alpha', 'migrated', '{"notices":[{},{},{}]}', NULL);
	`)

	// 3. Seed foldport-launch.log
	logPath := filepath.Join(tmp, "foldport.log")
	logLines := strings.Join([]string{
		"2026/12/07 18:10:00 INFO foldport history offers issued request_id=r1 batch_id=r1 session=sess-alpha profile=migrated group=work offer_ids=\"[o1]\"",
		"2026/12/07 18:10:05 INFO foldport provider call operation=tool_output_trim provider=magpie model=group/foldport-summary result=inline_fallback elapsed=200ms",
		"2026/12/07 18:10:06 INFO foldport provider call operation=tool_output_trim provider=magpie model=group/foldport-summary result=trimmed elapsed=200ms",
		"2026/12/07 18:15:00 INFO foldport submitted summary batch applied session=sess-alpha request_id=r2 profile=migrated group=work reason=pressure folds=11",
		"2026/12/07 18:19:30 Foldport listening on 127.0.0.1:18644 (net/http)",
		"2026/12/07 18:25:00 INFO foldport provider call operation=history_summary provider=magpie model=group/foldport-summary result=generated elapsed=3s",
		"2026/12/07 18:25:10 INFO foldport provider call operation=history_summary provider=magpie model=group/foldport-summary result=original elapsed=7s",
	}, "\n")
	if err := os.WriteFile(logPath, []byte(logLines+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Seed Magpie usage.jsonl covering every major bust cause + omp-side + aux
	usagePath := filepath.Join(tmp, "usage.jsonl")
	wsTrue := true
	recs := []map[string]any{
		// Warm baseline
		{"t": base.Add(9 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 2000, "out": 200, "cache_read": 350000, "up_bytes": 45000, "plain_bytes": 2400000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 1: offer_notice_budget_flush (-8500 tokens at 18:10:02)
		{"t": base.Add(10*time.Minute + 2*time.Second).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 304332, "out": 200, "cache_read": 39168, "up_bytes": 2380000, "plain_bytes": 2380000, "ws": wsTrue, "session": "sess-alpha"},
		// Warm again
		{"t": base.Add(14 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 2000, "out": 200, "cache_read": 348000, "up_bytes": 45000, "plain_bytes": 2400000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 2: submitted_fold_apply at 18:15:01
		{"t": base.Add(15*time.Minute + time.Second).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 290000, "out": 200, "cache_read": 39168, "up_bytes": 2300000, "plain_bytes": 2300000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 3: proxy_restart at 18:19:30 -> bust at 18:20:00
		{"t": base.Add(20 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 330000, "out": 200, "cache_read": 0, "up_bytes": 2310000, "plain_bytes": 2310000, "ws": wsTrue, "session": "sess-alpha"},
		// Warm again
		{"t": base.Add(21 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 1000, "out": 200, "cache_read": 330000, "up_bytes": 45000, "plain_bytes": 2310000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 4: provider_failover
		{"t": base.Add(22 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "chatgpt-api", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 332000, "out": 200, "cache_read": 0, "up_bytes": 2310000, "plain_bytes": 2310000, "ws": wsTrue, "session": "sess-alpha"},
		// Warm again
		{"t": base.Add(23 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "chatgpt-api", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 1000, "out": 200, "cache_read": 332000, "up_bytes": 45000, "plain_bytes": 2310000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 5: compaction (333k -> 85k)
		{"t": base.Add(24 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "chatgpt-api", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 85000, "out": 200, "cache_read": 0, "up_bytes": 600000, "plain_bytes": 600000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 6: idle_ttl (10m later, cr=0)
		{"t": base.Add(34 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "chatgpt-api", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 86000, "out": 200, "cache_read": 0, "up_bytes": 610000, "plain_bytes": 610000, "ws": wsTrue, "session": "sess-alpha"},
		// Cause 7: unknown_prefix_mutation (30s later, same provider, FULL resend, cr=0)
		{"t": base.Add(34*time.Minute + 30*time.Second).Format(time.RFC3339), "agent": "omp", "provider": "chatgpt-api", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 87000, "out": 200, "cache_read": 0, "up_bytes": 620000, "plain_bytes": 620000, "ws": wsTrue, "session": "sess-alpha"},
		// omp-side request (large uncached spend)
		{"t": base.Add(40 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "codex", "req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "in": 250000, "out": 30, "cache_read": 0, "up_bytes": 1800000, "plain_bytes": 1800000, "ws": wsTrue, "session": "omp-side-123"},
		// Foldport aux call
		{"t": base.Add(41 * time.Minute).Format(time.RFC3339), "agent": "Go-http-client", "provider": "dongcc", "req": "group/foldport-summary", "served": "OxygenLLM-4B", "in": 4000, "out": 400, "cache_read": 0, "up_bytes": 12000, "plain_bytes": 12000, "session": ""},
	}
	var usageBuf strings.Builder
	for _, r := range recs {
		raw, _ := json.Marshal(r)
		usageBuf.Write(raw)
		usageBuf.WriteByte('\n')
	}
	if err := os.WriteFile(usagePath, []byte(usageBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. Seed OMP session JSONL with foldport_submit_summary + early retrieve + ref search + checkpoint loop
	ompFile := filepath.Join(ompSessDir, "2026-12-07T00-00-00Z_sess-alpha.jsonl")
	ompLines := []string{
		`{"type":"message","timestamp":"2026-12-07T10:15:00Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_submit_summary","arguments":{"summaries":[]}}]}}`,
		`{"type":"message","timestamp":"2026-12-07T10:15:30Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_retrieve","arguments":{"ref":"fp_1"}}]}}`,
		`{"type":"message","timestamp":"2026-12-07T10:16:00Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_search","arguments":{"query":"panic","ref":"fp_1"}}]}}`,
		`{"type":"message","timestamp":"2026-12-07T10:16:30Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_task_checkpoint","arguments":{"action":"save"}}]}}`,
		`{"type":"message","timestamp":"2026-12-07T10:17:00Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_task_checkpoint","arguments":{"action":"inspect"}}]}}`,
		`{"type":"message","timestamp":"2026-12-07T10:17:30Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_task_checkpoint","arguments":{"action":"save"}}]}}`,
	}
	if err := os.WriteFile(ompFile, []byte(strings.Join(ompLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run Evaluate
	report, err := Evaluate(context.Background(), Config{
		StateDir:        stateDir,
		LogPath:         logPath,
		MagpieUsagePath: usagePath,
		OMPDir:          filepath.Join(tmp, "omp"),
		Window:          2 * time.Hour,
		Now:             now,
	})
	if err != nil {
		t.Fatalf("Evaluate failed: %v", err)
	}

	if !report.Sources.FoldportMetrics || !report.Sources.FoldportArchive || !report.Sources.FoldportLog || !report.Sources.MagpieUsage || !report.Sources.OMPSessions {
		t.Fatalf("expected all 5 sources active, got %+v", report.Sources)
	}

	// Verify all 7 distinct bust causes were attributed
	expectedCauses := []string{
		CauseOfferNoticeBudget,
		CauseSubmittedFoldApply,
		CauseProxyRestart,
		CauseProviderFailover,
		CauseCompaction,
		CauseIdleTTL,
		CauseUnknownPrefixMutate,
	}
	for _, c := range expectedCauses {
		if report.Cache.BustByCause[c].Count != 1 {
			t.Errorf("expected cause %q count=1, got %+v", c, report.Cache.BustByCause[c])
		}
	}

	if report.ROI.Side.Requests != 1 || report.ROI.Side.UncachedTokens != 250000 {
		t.Errorf("unexpected side traffic: %+v", report.ROI.Side)
	}
	if report.ROI.Aux.Requests != 1 {
		t.Errorf("unexpected aux traffic: %+v", report.ROI.Aux)
	}
	if report.Fidelity.EvalTrimmedCount != 1 || report.Fidelity.EvalLegacyCount != 1 || report.Fidelity.JevFullPinnedCount != 1 {
		t.Errorf("unexpected jev/eval counts: %+v", report.Fidelity)
	}
	if report.Fidelity.RetrieveCalls != 1 || report.Fidelity.EarlyRetrieveCount != 1 || report.Fidelity.RefSearchCalls != 1 || report.Fidelity.CheckpointLoopCount != 1 {
		t.Errorf("unexpected OMP fidelity metrics: %+v", report.Fidelity)
	}
	if report.Policy.HistorySummaryCalls != 2 || report.Policy.HistorySummaryFailures != 1 {
		t.Errorf("unexpected policy summary stats: %+v", report.Policy)
	}

	// Verify Markdown rendering contains key sections
	md := RenderMarkdown(report)
	if !strings.Contains(md, "offer_notice_budget_flush") || !strings.Contains(md, "omp-side") {
		t.Errorf("markdown missing expected diagnostics:\n%s", md)
	}

	// Verify Store persistence (snapshots + eval_runs)
	store, err := OpenStore(DefaultStorePath(stateDir))
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer store.Close()

	snapID, err := store.SaveSnapshot(context.Background(), report)
	if err != nil || snapID <= 0 {
		t.Fatalf("SaveSnapshot failed: id=%d err=%v", snapID, err)
	}
	loaded, err := store.LatestSnapshot(context.Background(), report.Window)
	if err != nil {
		t.Fatalf("LatestSnapshot failed: %v", err)
	}
	if loaded.Cache.BustCount != report.Cache.BustCount || loaded.Health.Score != report.Health.Score {
		t.Errorf("loaded snapshot mismatch: got %+v vs %+v", loaded.Health, report.Health)
	}

	runID, err := store.RecordRun(context.Background(), EvalRun{
		Kind:      "l3_cache_gate",
		Suite:     "codex/gpt-6.2-sol",
		CommitSHA: "e8491d4",
		Passed:    true,
		Score:     98.5,
		Summary:   "3/3 groups passed",
	})
	if err != nil || runID <= 0 {
		t.Fatalf("RecordRun failed: id=%d err=%v", runID, err)
	}
	runs, err := store.ListRuns(context.Background(), 10)
	if err != nil || len(runs) != 1 || !runs[0].Passed || runs[0].CommitSHA != "e8491d4" {
		t.Fatalf("ListRuns unexpected: %+v err=%v", runs, err)
	}
}

func TestEvaluateGracefulWithoutOptionalSources(t *testing.T) {
	tmp := t.TempDir()
	report, err := Evaluate(context.Background(), Config{
		StateDir: tmp,
		Window:   6 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Evaluate without optional sources failed: %v", err)
	}
	if report.Sources.MagpieUsage || report.Sources.OMPSessions || report.Sources.FoldportLog {
		t.Errorf("expected optional sources false, got %+v", report.Sources)
	}
	if report.Health.Grade != "A" || report.Health.Score != 100 {
		t.Errorf("expected baseline clean score 100/A when no failures, got %+v", report.Health)
	}
}

func seedSQLite(t *testing.T, path, schema string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
}
