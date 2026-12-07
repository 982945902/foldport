package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCacheGateOutput(t *testing.T) {
	jsonl := strings.Join([]string{
		`{"event":"group","group":1,"passed":true,"input_reduction_pct":28.5,"folded_stable_uncached_median":240}`,
		`{"event":"group","group":2,"passed":true,"input_reduction_pct":28.1,"folded_stable_uncached_median":250}`,
		`{"event":"group","group":3,"passed":false,"input_reduction_pct":27.9,"folded_stable_uncached_median":4100}`,
		`{"event":"summary","passed":true,"groups_passed":2,"groups_total":3}`,
	}, "\n")

	rep, err := ParseCacheGateOutput([]byte(jsonl), "codex/gpt-6.2-sol", "abc1234", 0)
	if err != nil {
		t.Fatalf("ParseCacheGateOutput failed: %v", err)
	}
	if !rep.Passed || rep.GroupsPassed != 2 || rep.GroupsTotal != 3 || rep.Outcome != "pass" {
		t.Fatalf("unexpected gate report: %+v", rep)
	}
	if rep.ReductionPct < 27.5 || rep.ReductionPct > 29.0 {
		t.Fatalf("unexpected reduction pct: %.2f", rep.ReductionPct)
	}
	run := rep.ToEvalRun()
	if run.Kind != "l3_cache_gate" || !run.Passed || run.CommitSHA != "abc1234" {
		t.Fatalf("unexpected EvalRun: %+v", run)
	}

	// Exit code 2 should map to inconclusive & passed=false
	inc, err := ParseCacheGateOutput([]byte(`{}`), "codex/gpt-6.2-sol", "abc1234", 2)
	if err != nil || inc.Passed || inc.Outcome != "inconclusive" {
		t.Fatalf("expected inconclusive failure, got %+v err=%v", inc, err)
	}
}

func TestEvaluateSummaryQuality(t *testing.T) {
	tmp := t.TempDir()
	groupDir := filepath.Join(tmp, "groups", "work")
	if err := os.MkdirAll(groupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedSQLite(t, filepath.Join(groupDir, "archive.sqlite"), `
		CREATE TABLE history_summaries (session TEXT, ref TEXT, topic TEXT, summary TEXT, start_ref TEXT, end_ref TEXT);
		CREATE TABLE archive_entries (id INTEGER PRIMARY KEY, session TEXT, ref TEXT, kind TEXT, body TEXT, expires INTEGER);
		INSERT INTO archive_entries(session, ref, kind, body) VALUES (
			's1', 'fp_good000001', 'history_block',
			'Investigated internal/history/offer_notices.go and internal/history/trigger.go where 24576 byte budget caused 910438 wasted tokens in session 01a2086b. Verified fix plan in docs/eval-system.md.'
		);
		INSERT INTO history_summaries VALUES (
			's1', 'fp_good000001', 'Offer notice budget root cause',
			'Confirmed root cause in internal/history/offer_notices.go and internal/history/trigger.go: unthrottled pressure offers exceeded 24576 bytes every 7 turns, wasting 910438 tokens. Next step: add pressure cadence throttle and verify in docs/eval-system.md.',
			'm1', 'm5'
		);
		INSERT INTO history_summaries VALUES (
			's1', 'fp_leak000002', '',
			'Use foldport_submit_summary to summarize consumed history.',
			'm6', 'm8'
		);
	`)

	rep, err := EvaluateSummaryQuality(context.Background(), QualityConfig{
		StateDir:    tmp,
		SampleLimit: 20,
		CommitSHA:   "deadbeef",
	})
	if err != nil {
		t.Fatalf("EvaluateSummaryQuality failed: %v", err)
	}
	if rep.Sampled != 2 || rep.GroundedWithSource != 1 || rep.LeakCount != 1 {
		t.Fatalf("unexpected counts: %+v", rep)
	}
	if rep.Passed {
		t.Fatalf("expected Passed=false due to prompt_leak, got %+v", rep)
	}
	if rep.WorstSamples[0].Ref != "fp_leak000002" {
		t.Fatalf("expected leaked sample ranked worst, got %+v", rep.WorstSamples[0])
	}
	if rep.WorstSamples[1].Ref != "fp_good000001" || rep.WorstSamples[1].Score < 85 {
		t.Fatalf("expected grounded sample score >= 85, got %+v", rep.WorstSamples[1])
	}
	md := RenderQualityMarkdown(rep)
	if !strings.Contains(md, "fp_leak000002") || !strings.Contains(md, "prompt_leak") {
		t.Errorf("markdown missing leak details:\n%s", md)
	}
}
