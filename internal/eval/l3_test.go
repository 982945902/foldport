package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCacheGateOutputNativeProtocol(t *testing.T) {
	// 1. Native pass (2/3 passing meets ceil(2*3/3)=2 threshold)
	passJSONL := strings.Join([]string{
		`{"pair":1,"passed":true,"median_input_savings":0.285,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":240}`,
		`{"pair":2,"passed":true,"median_input_savings":0.281,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":250}`,
		`{"pair":3,"passed":false,"median_input_savings":0.279,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":4100}`,
		`{"status":"pass","passing_pairs":2,"total_pairs":3}`,
	}, "\n")

	rep, err := ParseCacheGateOutput([]byte(passJSONL), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil {
		t.Fatalf("ParseCacheGateOutput(pass) failed: %v", err)
	}
	if !rep.Passed || rep.Outcome != "pass" || rep.ExitCode != 0 || rep.PairsPassed != 2 || rep.PairsTotal != 3 {
		t.Fatalf("unexpected pass report: %+v", rep)
	}
	if rep.ReductionPct < 28.0 || rep.ReductionPct > 28.2 {
		t.Fatalf("unexpected median reduction pct: %.2f", rep.ReductionPct)
	}
	if rep.StableUncached != 250 {
		t.Fatalf("expected median folded stable uncached 250, got %.1f", rep.StableUncached)
	}
	run := rep.ToEvalRun()
	if run.Kind != "l3_cache_gate" || run.Status != "pass" || !run.Passed || run.CommitSHA != "440e643" {
		t.Fatalf("unexpected EvalRun: %+v", run)
	}

	// 2. Native single-pair pass (exact review sample from fold_dev)
	singlePass := strings.Join([]string{
		`{"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":256}`,
		`{"status":"pass","passing_pairs":1,"total_pairs":1}`,
	}, "\n")
	sp, err := ParseCacheGateOutput([]byte(singlePass), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || !sp.Passed || sp.Outcome != "pass" || sp.PairsPassed != 1 || sp.PairsTotal != 1 || sp.ReductionPct != 25.0 {
		t.Fatalf("single-pair native pass failed: %+v err=%v", sp, err)
	}

	// 3. Native measured-failure (1/3 < 2/3 threshold)
	failJSONL := strings.Join([]string{
		`{"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":256}`,
		`{"pair":2,"passed":false,"median_input_savings":0.10,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":4096}`,
		`{"pair":3,"passed":false,"median_input_savings":0.12,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":4096}`,
		`{"status":"measured-failure","passing_pairs":1,"total_pairs":3}`,
	}, "\n")
	mf, err := ParseCacheGateOutput([]byte(failJSONL), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || mf.Passed || mf.Outcome != "measured-failure" || mf.ExitCode != 1 || mf.PairsPassed != 1 || mf.PairsTotal != 3 {
		t.Fatalf("unexpected measured-failure report: %+v err=%v", mf, err)
	}

	// Guard: even if status line claimed pass with 1/3 pairs, enforce >= 2/3 threshold
	bogusPass := strings.Replace(failJSONL, `"measured-failure"`, `"pass"`, 1)
	bp, err := ParseCacheGateOutput([]byte(bogusPass), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || bp.Passed || bp.Outcome != "measured-failure" {
		t.Fatalf("1/3 pairs must never pass 2/3 gate: %+v err=%v", bp, err)
	}

	// 4. Native missing-report (exit 2)
	missingJSONL := `{"status":"missing-report","reason":"response missing cached_tokens counter"}`
	mr, err := ParseCacheGateOutput([]byte(missingJSONL), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || mr.Passed || mr.Outcome != "missing-report" || mr.ExitCode != 2 || !strings.Contains(mr.Reason, "cached_tokens") {
		t.Fatalf("unexpected missing-report: %+v err=%v", mr, err)
	}

	// 5. Native invalid-experiment (exit 3)
	invalidJSONL := `{"status":"invalid-experiment","reason":"control history was modified"}`
	inv, err := ParseCacheGateOutput([]byte(invalidJSONL), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || inv.Passed || inv.Outcome != "invalid-experiment" || inv.ExitCode != 3 || !strings.Contains(inv.Reason, "control history") {
		t.Fatalf("unexpected invalid-experiment: %+v err=%v", inv, err)
	}

	// 6. Incomplete / conflicting evidence: 1 pair record vs terminal passing_pairs=1, total_pairs=3
	incompletePass := strings.Join([]string{
		`{"pair":1,"passed":true,"median_input_savings":0.25,"median_folded_stable_uncached":256}`,
		`{"status":"pass","passing_pairs":1,"total_pairs":3}`,
	}, "\n")
	inc, err := ParseCacheGateOutput([]byte(incompletePass), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || inc.Passed || inc.Outcome != "invalid-experiment" || inc.ExitCode != 3 {
		t.Fatalf("incomplete pair batch must be rejected as invalid-experiment (exit 3), got %+v err=%v", inc, err)
	}

	// 7. Empty status=pass with 0 pair records must NEVER pass
	emptyPass := `{"status":"pass"}`
	ep, err := ParseCacheGateOutput([]byte(emptyPass), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || ep.Passed || ep.Outcome != "invalid-experiment" || ep.ExitCode != 3 {
		t.Fatalf("empty status=pass must be rejected as invalid-experiment (exit 3), got %+v err=%v", ep, err)
	}

	// 8. Truncated JSONL (pair record without terminal status line) must NEVER pass
	missingTerminal := `{"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,"folded_first_uncached":26000,"median_control_stable_uncached":128,"median_folded_stable_uncached":256}`
	mt, err := ParseCacheGateOutput([]byte(missingTerminal), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || mt.Passed || mt.Outcome != "invalid-experiment" || mt.ExitCode != 3 || !strings.Contains(mt.Reason, "terminal status") {
		t.Fatalf("truncated JSONL without terminal status must be rejected as invalid-experiment (exit 3), got %+v err=%v", mt, err)
	}

	// 9. Full native fold_cache.py stream: per-request traces (arm+stage) + pair summaries + terminal status
	nativeWithTraces := strings.Join([]string{
		`{"pair":1,"arm":"control","stage":"first","provider":"codex","model":"codex/gpt-6.2-sol","input":32000,"cached":0,"uncached":32000,"snapshot_input":32000,"snapshot_cached":0,"estimated_fold_saved":0}`,
		`{"pair":1,"arm":"control","stage":"stable-1","provider":"codex","model":"codex/gpt-6.2-sol","input":32000,"cached":31872,"uncached":128,"snapshot_input":32000,"snapshot_cached":31872,"estimated_fold_saved":0}`,
		`{"pair":1,"arm":"folded","stage":"first","provider":"codex","model":"codex/gpt-6.2-sol","input":24000,"cached":0,"uncached":24000,"snapshot_input":24000,"snapshot_cached":0,"estimated_fold_saved":8000}`,
		`{"pair":1,"arm":"folded","stage":"stable-1","provider":"codex","model":"codex/gpt-6.2-sol","input":24000,"cached":23744,"uncached":256,"snapshot_input":24000,"snapshot_cached":23744,"estimated_fold_saved":8000}`,
		`{"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,"folded_first_uncached":24000,"median_control_stable_uncached":128,"median_folded_stable_uncached":256}`,
		`{"status":"pass","passing_pairs":1,"total_pairs":1}`,
	}, "\n")
	nt, err := ParseCacheGateOutput([]byte(nativeWithTraces), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || !nt.Passed || nt.Outcome != "pass" || nt.ExitCode != 0 || nt.PairsPassed != 1 || nt.PairsTotal != 1 || nt.TraceEventsCount != 4 || nt.ReductionPct != 25.0 || nt.StableUncached != 256 {
		t.Fatalf("native stream with per-request traces should PASS cleanly, got %+v err=%v", nt, err)
	}

	// 10. Duplicate pair summary lines must still be rejected even when traces are present
	dupSummary := strings.Join([]string{
		`{"pair":1,"arm":"control","stage":"first","provider":"codex","model":"codex/gpt-6.2-sol","input":32000,"cached":0,"uncached":32000}`,
		`{"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,"folded_first_uncached":24000,"median_control_stable_uncached":128,"median_folded_stable_uncached":256}`,
		`{"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,"folded_first_uncached":24000,"median_control_stable_uncached":128,"median_folded_stable_uncached":256}`,
		`{"status":"pass","passing_pairs":2,"total_pairs":2}`,
	}, "\n")
	ds, err := ParseCacheGateOutput([]byte(dupSummary), "codex/gpt-6.2-sol", "440e643", -1)
	if err != nil || ds.Passed || ds.Outcome != "invalid-experiment" || ds.ExitCode != 3 {
		t.Fatalf("duplicate pair summary must still be rejected as invalid-experiment, got %+v err=%v", ds, err)
	}
}

func TestEvaluateSummaryQualityAndEmptyState(t *testing.T) {
	// Empty state must report insufficient_data, NOT PASS/100.
	emptyDir := t.TempDir()
	emptyRep, err := EvaluateSummaryQuality(context.Background(), QualityConfig{StateDir: emptyDir})
	if err != nil {
		t.Fatalf("EvaluateSummaryQuality(empty) failed: %v", err)
	}
	if emptyRep.Status != "insufficient_data" || emptyRep.Passed || emptyRep.Score != 0 || emptyRep.Sampled != 0 {
		t.Fatalf("empty quality audit must report insufficient_data/false/0, got %+v", emptyRep)
	}
	emptyRun := emptyRep.ToEvalRun()
	if emptyRun.Status != "insufficient_data" || emptyRun.Passed {
		t.Fatalf("empty EvalRun mismatch: %+v", emptyRun)
	}
	if !strings.Contains(RenderQualityMarkdown(emptyRep), "数据不足") {
		t.Errorf("empty quality markdown missing 数据不足:\n%s", RenderQualityMarkdown(emptyRep))
	}

	// Populated archive with grounded good summary + leaked bad summary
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
		CommitSHA:   "440e643",
	})
	if err != nil {
		t.Fatalf("EvaluateSummaryQuality failed: %v", err)
	}
	if rep.Sampled != 2 || rep.GroundedWithSource != 1 || rep.LeakCount != 1 {
		t.Fatalf("unexpected counts: %+v", rep)
	}
	if rep.Passed || rep.Status != "fail" {
		t.Fatalf("expected Passed=false/fail due to prompt_leak, got %+v", rep)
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
