package eval

import (
	"context"
	"strings"
	"testing"
)

func TestRunReplaySuiteDeterministic(t *testing.T) {
	rep, err := RunReplaySuite(context.Background(), "test-sha")
	if err != nil {
		t.Fatalf("RunReplaySuite failed: %v", err)
	}
	if rep.ScenariosTotal != 5 {
		t.Fatalf("expected 5 golden scenarios, got %d", rep.ScenariosTotal)
	}
	for _, sc := range rep.Scenarios {
		if sc.RawInputBytes > 0 {
			t.Logf("%s: %d -> %d input bytes, %.2f%% saved", sc.Name, sc.RawInputBytes, sc.ProjectedInputBytes, sc.CompressionSavings*100)
			if sc.ProjectedInputBytes <= 0 || sc.CompressionSavings != float64(sc.RawInputBytes-sc.ProjectedInputBytes)/float64(sc.RawInputBytes) {
				t.Errorf("inconsistent replay savings for %s", sc.Name)
			}
		}
		if !sc.Passed {
			t.Errorf("scenario %s failed: %v", sc.Name, sc.Failures)
		}
		if !sc.RestartByteIdentical {
			t.Errorf("scenario %s not byte-identical across restart", sc.Name)
		}
	}
	if !rep.Passed {
		t.Fatalf("expected replay suite passed, got score=%.1f", rep.Score)
	}
	run := rep.ToEvalRun()
	if run.Kind != "l2_replay" || run.Suite != ReplaySuiteName || !run.Passed || run.DetailsRaw == "" {
		t.Fatalf("unexpected EvalRun conversion: %+v", run)
	}
	md := RenderReplayMarkdown(rep, nil)
	if !strings.Contains(md, "prefix_stability_across_offers") || !strings.Contains(md, "branch_compaction_and_ref_search") {
		t.Errorf("markdown missing scenarios:\n%s", md)
	}
}

func TestDiffReplayReports(t *testing.T) {
	base := &ReplayReport{
		Score:                  85.0,
		MeanPrefixStability:    0.92,
		MeanCompressionSavings: 0.30,
		TotalUnplannedBreaks:   2,
		Scenarios: []ReplayScenario{
			{Name: "s1", Passed: true, PrefixStability: 0.90, UnplannedPrefixBreaks: 2},
		},
	}
	cand := &ReplayReport{
		Score:                  97.5,
		MeanPrefixStability:    1.0,
		MeanCompressionSavings: 0.35,
		TotalUnplannedBreaks:   0,
		Scenarios: []ReplayScenario{
			{Name: "s1", Passed: true, PrefixStability: 1.0, UnplannedPrefixBreaks: 0},
		},
	}
	diff := DiffReplayReports(base, cand)
	if len(diff.Regressions) != 0 || len(diff.Improvements) < 2 {
		t.Fatalf("unexpected diff: %+v", diff)
	}
}
