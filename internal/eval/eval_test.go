package eval

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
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

	// 1. Seed prompt-metrics.sqlite using main's real INTEGER Unix-nanosecond schema
	// Include one in-window session (sess-alpha, 120000) and one out-of-window session (sess-stale, 12345).
	inWindowNs := base.Add(90 * time.Minute).UnixNano()
	staleNs := base.Add(-2 * time.Hour).UnixNano()
	seedSQLite(t, filepath.Join(stateDir, "prompt-metrics.sqlite"), fmt.Sprintf(`
		CREATE TABLE prompt_metrics (
			storage_group TEXT NOT NULL,
			session TEXT NOT NULL,
			first_at INTEGER NOT NULL,
			latest_at INTEGER NOT NULL,
			requests INTEGER NOT NULL,
			total_saved_tokens INTEGER NOT NULL,
			snapshot BLOB NOT NULL,
			PRIMARY KEY (storage_group, session)
		) WITHOUT ROWID;
		CREATE TABLE prompt_savings (
			storage_group TEXT NOT NULL,
			session TEXT NOT NULL,
			first_saved_tokens INTEGER NOT NULL,
			replay_saved_tokens INTEGER NOT NULL,
			PRIMARY KEY (storage_group, session)
		) WITHOUT ROWID;
		INSERT INTO prompt_metrics VALUES ('work', 'sess-alpha', %d, %d, 42, 120000, '{"at":"2026-12-07T11:30:00Z","model":"auto/gpt-6.2-sol","window":500000,"sentTokens":350000}');
		INSERT INTO prompt_metrics VALUES ('work', 'sess-stale', %d, %d, 5, 12345, '{"at":"2026-12-07T08:00:00Z","model":"auto/gpt-6.2-sol","window":500000,"sentTokens":40000}');
		INSERT INTO prompt_savings VALUES ('work', 'sess-alpha', 20000, 100000);
		INSERT INTO prompt_savings VALUES ('work', 'sess-stale', 2345, 10000);
	`, inWindowNs, inWindowNs, staleNs, staleNs))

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

	// 4. Seed Magpie usage.jsonl covering bust attribution and every traffic category.
	usagePath := filepath.Join(tmp, "usage.jsonl")
	wsTrue := true
	const sideHash = "0123456789abcdef0123456789abcdef0123456789abcdef"
	advisorSession := "omp-advisor-" + strings.Repeat("a", 64)
	ompTraffic := func(session string, uncached, cached int64) map[string]any {
		return map[string]any{
			"t": base.Add(40 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "codex",
			"req": "group/auto-gpt-6-2-sol", "served": "gpt-6.2-sol", "session": session,
			"in": uncached, "cache_read": cached, "out": 30,
		}
	}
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
		ompTraffic("omp-side-"+sideHash, 250000, 0),
		ompTraffic("omp-side-composer-prediction-"+sideHash, 900000, 900000),
		ompTraffic("omp-side-recap-"+sideHash, 900000, 0),
		ompTraffic("omp-side-task-completion-probe-"+sideHash, 900000, 0),
		ompTraffic("omp-side-other-"+sideHash, 600000, 140000),
		ompTraffic("", 10000, 0),
		ompTraffic(advisorSession, 900000, 250000),
		// Foldport aux call
		{"t": base.Add(41 * time.Minute).Format(time.RFC3339), "agent": "Go-http-client", "provider": "dongcc", "req": "group/foldport-summary", "served": "OxygenLLM-4B", "in": 4000, "out": 400, "cache_read": 0, "up_bytes": 12000, "plain_bytes": 12000, "session": ""},
		{"t": base.Add(41 * time.Minute).Format(time.RFC3339), "agent": "omp", "provider": "dongcc", "req": "group/jev", "served": "OxygenLLM-4B", "in": 3000, "out": 200},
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
	// Stale session's 12,345 tokens MUST be excluded from the 2h report.
	if report.ROI.FoldportSavedTokens != 120000 || report.ROI.FirstSavedTokens != 20000 || report.ROI.ReplaySavedTokens != 100000 {
		t.Fatalf("out-of-window savings leaked into report: saved=%d first=%d replay=%d",
			report.ROI.FoldportSavedTokens, report.ROI.FirstSavedTokens, report.ROI.ReplaySavedTokens)
	}
	if !report.ROI.UpstreamTrafficAvailable {
		t.Fatalf("expected UpstreamTrafficAvailable=true when Magpie window traffic exists")
	}
	if report.ROI.WindowROIDataAvailable {
		t.Fatalf("expected WindowROIDataAvailable=false without same-window Foldport attributable delta")
	}
	if math.Abs(report.ROI.UpstreamCacheDiscountUSD-3.0390048) > 1e-9 {
		t.Fatalf("expected upstream cache discount from main and Advisor reads, got %.6f", report.ROI.UpstreamCacheDiscountUSD)
	}
	for _, s := range report.Sessions {
		if s.Session == "sess-stale" {
			t.Fatalf("stale out-of-window session should not appear in report.Sessions")
		}
		if s.Session == advisorSession {
			t.Fatalf("Advisor should not appear as a main session: %+v", s)
		}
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

	roi := report.ROI
	if roi.Main.Requests != 11 || roi.Main.UncachedTokens != 1520332 || report.Cache.TotalRequests != 11 {
		t.Errorf("unexpected main traffic: %+v, cache requests=%d", roi.Main, report.Cache.TotalRequests)
	}
	if roi.Advisor.Requests != 1 || roi.Advisor.UncachedTokens != 900000 || roi.Advisor.CachedTokens != 250000 || roi.Advisor.EstimatedUSD <= 0 {
		t.Errorf("unexpected Advisor traffic: %+v", roi.Advisor)
	}
	if roi.Side.Requests != 6 || roi.Side.UncachedTokens != 3560000 || roi.Side.CachedTokens != 1040000 {
		t.Errorf("unexpected side traffic: %+v", roi.Side)
	}
	wantSide := map[string]struct {
		requests int
		uncached int64
	}{
		"composer-prediction":   {1, 900000},
		"recap":                 {1, 900000},
		"task-completion-probe": {1, 900000},
		"other":                 {1, 600000},
		"unknown":               {2, 260000},
	}
	if len(roi.SideByPurpose) != len(wantSide) {
		t.Errorf("unexpected traffic purposes: %+v", roi.SideByPurpose)
	}
	var sideCost float64
	for purpose, want := range wantSide {
		got := roi.SideByPurpose[purpose]
		if got.Requests != want.requests || got.UncachedTokens != want.uncached || got.EstimatedUSD <= 0 {
			t.Errorf("unexpected %s traffic: %+v", purpose, got)
		}
		sideCost += got.EstimatedUSD
	}
	if math.Abs(roi.Side.EstimatedUSD-sideCost) > 1e-9 {
		t.Errorf("side spend %f should include all purpose costs totaling %f", roi.Side.EstimatedUSD, sideCost)
	}
	tracked := roi.TrackedSide
	if tracked == nil || tracked.Requests != 3 || tracked.UncachedTokens != 860000 || tracked.CachedTokens != 140000 || tracked.CacheHitRate != 0.14 {
		t.Errorf("unexpected tracked side traffic: %+v", tracked)
	} else if want := roi.SideByPurpose["other"].EstimatedUSD + roi.SideByPurpose["unknown"].EstimatedUSD; math.Abs(tracked.EstimatedUSD-want) > 1e-9 {
		t.Errorf("tracked side spend %f should equal other and unknown costs totaling %f", tracked.EstimatedUSD, want)
	}
	if roi.SideToMainUncachedRatio != 3560000.0/1520332 || roi.TrackedSideToMainUncachedRatio != 860000.0/1520332 {
		t.Errorf("unexpected overall and tracked ratios: %f and %f", roi.SideToMainUncachedRatio, roi.TrackedSideToMainUncachedRatio)
	}
	var sideAlert Alert
	for _, alert := range report.Health.Alerts {
		if alert.Code == "OMP_SIDE_SPEND_HIGH" {
			sideAlert = alert
		}
	}
	if sideAlert.Severity != "medium" || !strings.Contains(sideAlert.Title, "0.57x") || !strings.Contains(sideAlert.Detail, "860,000") {
		t.Errorf("side alert should use tracked traffic: %+v", sideAlert)
	}
	// Cache rate and unknown busts are diagnostic. Checkpoint loops and tracked side spend still lower health.
	if report.Health.Score != 92 {
		t.Errorf("expected health score 92 without cache penalties, got %d", report.Health.Score)
	}
	if roi.Aux.Requests != 2 || roi.Aux.UncachedTokens != 7000 {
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
	for _, want := range []string{"offer_notice_budget_flush", "omp-side（合计）", "输入预测（已接受）", "会话回顾（已接受）", "任务完成探测（已接受）", "| 其他 |", "用途未知", "计入评分的侧通道", "| Advisor |"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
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
	if loaded.ROI.TrackedSide == nil || loaded.ROI.TrackedSide.Requests != 3 || loaded.ROI.SideByPurpose["unknown"].Requests != 2 || loaded.ROI.Advisor.Requests != 1 {
		t.Errorf("stored snapshot lost classified traffic: %+v", loaded.ROI)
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

func TestTaskNotesDoNotTriggerCheckpointLoopOrEarlyRetrieval(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var journal strings.Builder
	for _, action := range []string{"remember", "recall", "forget"} {
		fmt.Fprintf(&journal, `{"timestamp":"2026-12-07T10:00:00Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_task_checkpoint","arguments":{"action":%q}}]}}`+"\n", action)
	}
	journal.WriteString(`{"timestamp":"2026-12-07T10:00:01Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"foldport_retrieve","arguments":{"ref":"fp_1"}}]}}`)
	if err := os.WriteFile(filepath.Join(dir, "notes.jsonl"), []byte(journal.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 12, 7, 10, 1, 0, 0, time.UTC)
	got, ok, err := collectOMPSessions(root, time.Time{}, end)
	if err != nil || !ok || got.retrieveCalls != 1 || got.taskCheckpointCalls != 0 || got.checkpointLoops != 0 || got.earlyRetrieveCount != 0 {
		t.Fatalf("notes changed the checkpoint or retrieval metrics: %+v, %v", got, err)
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
	if report.Health.Status != "insufficient_data" || report.Health.Grade != "N/A" || report.Health.Score != 0 {
		t.Errorf("empty state must report insufficient_data/N/A/0, got %+v", report.Health)
	}
	if report.ROI.WindowROIDataAvailable {
		t.Errorf("empty state must have WindowROIDataAvailable=false")
	}
	md := RenderMarkdown(report)
	if !strings.Contains(md, "数据不足") {
		t.Errorf("expected Markdown to indicate 数据不足:\n%s", md)
	}
}

func TestEvaluateMetricsOnlyNoWindowROILeak(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	staleNs := now.Add(-30 * time.Hour).UnixNano()
	freshNs := now.Add(-1 * time.Hour).UnixNano()
	seedSQLite(t, filepath.Join(tmp, "prompt-metrics.sqlite"), fmt.Sprintf(`
		CREATE TABLE prompt_metrics (
			storage_group TEXT NOT NULL, session TEXT NOT NULL,
			first_at INTEGER NOT NULL, latest_at INTEGER NOT NULL,
			requests INTEGER NOT NULL, total_saved_tokens INTEGER NOT NULL,
			snapshot BLOB NOT NULL, PRIMARY KEY (storage_group, session)
		) WITHOUT ROWID;
		INSERT INTO prompt_metrics VALUES ('work', 'old-sess', %d, %d, 10, 12345, '{"at":"2026-12-06T14:00:00Z","model":"auto/gpt-6.2-sol","window":500000,"sentTokens":10000}');
		INSERT INTO prompt_metrics VALUES ('work', 'new-sess', %d, %d, 3, 5000, '{"at":"2026-12-07T19:00:00Z","model":"auto/gpt-6.2-sol","window":500000,"sentTokens":15000}');
	`, staleNs, staleNs, freshNs, freshNs))

	rep, err := Evaluate(context.Background(), Config{
		StateDir: tmp,
		Window:   24 * time.Hour,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("Evaluate failed: %v", err)
	}
	if rep.ROI.FoldportSavedTokens != 5000 {
		t.Fatalf("expected only in-window cumulative 5000, got %d", rep.ROI.FoldportSavedTokens)
	}
	if rep.ROI.WindowROIDataAvailable {
		t.Fatalf("without Magpie incremental data, WindowROIDataAvailable must be false")
	}
	md := RenderMarkdown(rep)
	if !strings.Contains(md, "Foldport Window Net ROI**: **数据不足**") {
		t.Errorf("expected Foldport Window Net ROI insufficient data note in markdown:\n%s", md)
	}
}

func TestEvaluateMagpieOnlyDoesNotAttributeCacheDiscountToFoldportROI(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	usagePath := filepath.Join(tmp, "magpie-only.jsonl")
	lines := `{"t":"2026-12-07T12:40:46Z","agent":"omp","provider":"codex","req":"group/auto-gpt-6-2-sol","served":"gpt-6.2-sol","in":2000,"out":200,"cache_read":350000,"session":"ordinary-cache-fixture","status":200,"ep":"/v1/responses"}` + "\n" +
		`{"t":"2026-12-07T12:41:00Z","agent":"omp","provider":"codex","req":"group/auto-gpt-6-2-sol","in":500000,"session":"omp-side-recap-0123456789abcdef0123456789abcdef0123456789abcdef"}` + "\n"
	if err := os.WriteFile(usagePath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := Evaluate(context.Background(), Config{
		StateDir:        filepath.Join(tmp, "empty-state"),
		MagpieUsagePath: usagePath,
		Window:          24 * time.Hour,
		Now:             now,
	})
	if err != nil {
		t.Fatalf("Evaluate(magpie-only) failed: %v", err)
	}
	if rep.Sources.FoldportMetrics || rep.ROI.FoldportSavedTokens != 0 {
		t.Fatalf("expected no Foldport metrics/savings, got sources=%+v saved=%d", rep.Sources, rep.ROI.FoldportSavedTokens)
	}
	if !rep.ROI.UpstreamTrafficAvailable || rep.ROI.UpstreamCacheDiscountUSD < 0.62 || rep.ROI.UpstreamCacheDiscountUSD > 0.64 {
		t.Fatalf("expected upstream cache discount ~$0.63 separated from Foldport ROI, got %+v", rep.ROI)
	}
	if rep.ROI.WindowROIDataAvailable || rep.ROI.NetROIUSD != 0 {
		t.Fatalf("ordinary Magpie cache hit must NOT set WindowROIDataAvailable=true or NetROIUSD=$0.63: %+v", rep.ROI)
	}
	if rep.ROI.SideToMainUncachedRatio != 250 || rep.ROI.TrackedSideToMainUncachedRatio != 0 || rep.ROI.TrackedSide == nil || rep.ROI.TrackedSide.Requests != 0 {
		t.Errorf("accepted-only traffic should remain visible and carry no tracked spend: %+v", rep.ROI)
	}
	if rep.Health.Score != 100 || len(rep.Health.Alerts) != 0 {
		t.Errorf("accepted-only traffic should carry no health penalty or alert: %+v", rep.Health)
	}
	md := RenderMarkdown(rep)
	if !strings.Contains(md, "Upstream Cache Discount") || !strings.Contains(md, "Foldport Window Net ROI**: **数据不足**") {
		t.Errorf("markdown should separate upstream discount and mark Foldport Window Net ROI insufficient:\n%s", md)
	}
}

func TestRenderMarkdownLegacySideTraffic(t *testing.T) {
	var report Report
	const legacy = `{"roi":{"side":{"requests":2,"estimatedUSD":1.25},"sideToMainUncachedRatio":0.65}}`
	if err := json.Unmarshal([]byte(legacy), &report); err != nil {
		t.Fatal(err)
	}
	if report.ROI.TrackedSide != nil || report.ROI.SideToMainUncachedRatio != 0.65 {
		t.Fatalf("legacy traffic should preserve its overall ratio: %+v", report.ROI)
	}
	md := RenderMarkdown(&report)
	if !strings.Contains(md, "| omp-side（合计） | 2 | 0 | 0 | 0 | 0 | 0.0% | $1.25 |") || strings.Contains(md, "计入评分的侧通道") {
		t.Errorf("legacy report should display the historical side total:\n%s", md)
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
