package eval

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
)

func pairedFixture(t *testing.T, candidateOutcome, candidateIssue string, candidateStatus int, omitCandidate bool) *bytes.Buffer {
	t.Helper()
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	emit := func(event pairedEvent) {
		t.Helper()
		if err := enc.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	const scenario = "immediate-recall"
	for i, arm := range pairedArms {
		if arm == "candidate" && omitCandidate {
			break
		}
		status, issue, outcome, lookups := 200, "", "direct_hit", 0
		if arm == "candidate" {
			status, issue, outcome = candidateStatus, candidateIssue, candidateOutcome
			if outcome == "recalled_hit" {
				lookups = 1
			}
		}
		uncached, cached, written, output := int64(100+i*10), int64(100), int64(0), int64(20)
		elapsed, ttft := float64(1000+i), float64(45+i)
		emit(pairedEvent{Event: "request", Scenario: scenario, PairID: 1, Arm: arm, Operation: "main", Status: status,
			Provider: "fixed-provider", Model: "fixed-model", RouteModel: "fixed-model", ResponseStatus: "completed", TTFT: &ttft, Issue: issue,
			Tokens: PairedTokens{&uncached, &cached, &written, &output}})
		if arm == "candidate" {
			emit(pairedEvent{Event: "request", Scenario: scenario, PairID: 1, Arm: arm, Operation: "mcp:foldport_retrieve", Status: 200})
			emit(pairedEvent{Event: "request", Scenario: scenario, PairID: 1, Arm: arm, Operation: "omp:handoff-source", Status: 200})
			aux, created := int64(22), int64(5)
			emit(pairedEvent{Event: "request", Scenario: scenario, PairID: 1, Arm: arm, Operation: "/v1/chat/completions", Status: 200,
				Provider: "fixed-provider", Model: "fixed-model", Tokens: PairedTokens{&aux, &written, &created, &output}})
		}
		emit(pairedEvent{Event: "arm", Scenario: scenario, PairID: 1, Arm: arm, Outcome: outcome, Lookups: lookups, ElapsedMS: &elapsed})
	}
	emit(pairedEvent{Event: "suite_end", Scenarios: []string{scenario}, PairsPer: 1, Provider: "fixed-provider", Model: "fixed-model"})
	return &raw
}

func TestPairedReleaseAndCostLedger(t *testing.T) {
	one, two, five := 1.0, 2.0, 5.0
	prices := PairedPrices{"fixed-provider": {"fixed-model": {&one, &one, &two, &five}}}
	report, err := ParsePairedLedger(pairedFixture(t, "recalled_hit", "", 200, false), prices, &ReplayReport{Passed: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	pair := report.Pairs[0]
	candidate := pair.Arms[2]
	if report.Status != "pass" || report.PricedPairs != 1 || candidate.Outcome != "recalled_hit" || candidate.LookupCalls != 1 ||
		candidate.BillableRequests != 2 || *candidate.Tokens.UncachedInput != 142 || *candidate.Tokens.CacheWrite != 5 || *candidate.Tokens.Output != 40 ||
		candidate.TTFTSamples != 1 || candidate.TTFTP95MS != nil || candidate.CostUSD == nil || math.Abs(*candidate.CostUSD-0.000452) > 1e-9 ||
		pair.VsCurrentUSD == nil || math.Abs(*pair.VsCurrentUSD-0.000142) > 1e-9 || *pair.VsOMPElapsedMS != 2 {
		t.Fatalf("unexpected paired report or incorrect accounting: %+v, arm: %+v", report, candidate)
	}
	saved := report.ToEvalRun()
	if !saved.Passed || saved.Kind != "l3_paired" || !json.Valid([]byte(saved.DetailsRaw)) {
		t.Fatalf("report did not round-trip to an Eval run: %+v", saved)
	}
}

func TestPairedVerdictKeepsFailuresAndMissingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, arm, issue, want string
		status                 int
		omit, replayPassed     bool
	}{
		{"unpriced", "recalled_hit", "", "pass", 200, false, true},
		{"candidate rejected", "miss", "", "fail", 400, false, true},
		{"candidate local gateway error", "miss", "", "fail", 502, false, true},
		{"observed upstream rate limit", "invalid", "", "insufficient_data", 429, false, true},
		{"candidate dropped route evidence", "miss", "route_missing", "fail", 200, false, true},
		{"pinned route drift", "direct_hit", "route_drift", "insufficient_data", 200, false, true},
		{"missing arm", "", "", "insufficient_data", 200, true, true},
		{"broken replay", "direct_hit", "", "fail", 200, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			if tc.status >= 400 {
				count = 1
			}
			report, err := ParsePairedLedger(pairedFixture(t, tc.arm, tc.issue, tc.status, tc.omit), nil, &ReplayReport{Passed: tc.replayPassed}, "test")
			if err != nil || report.Status != tc.want || report.PricedPairs != 0 || report.FailedRequests != count || report.Pairs[0].Arms[2].FailedRequests != count || report.Pairs[0].VsCurrentUSD != nil {
				t.Fatalf("want %s and no fabricated cost, got %+v: %v", tc.want, report, err)
			}
		})
	}
	if _, err := ParsePairedLedger(bytes.NewBufferString(`{"event":"suite_end","scenarios":["daily-fold","daily-fold"],"pairs_per_scenario":1,"provider":"p","model":"m"}`), nil, nil, ""); err == nil {
		t.Fatal("duplicate scenario scope passed ledger validation")
	}
}

func TestPairedCandidateMissSurvivesMissingReferenceArms(t *testing.T) {
	raw := bytes.NewBufferString(`{"event":"arm","scenario":"daily-fold","pair_id":1,"arm":"candidate","outcome":"miss","reason":"local_gateway_failure"}` + "\n" +
		`{"event":"suite_end","scenarios":["daily-fold"],"pairs_per_scenario":1,"provider":"p","model":"m"}` + "\n")
	report, err := ParsePairedLedger(raw, nil, &ReplayReport{Passed: true}, "test")
	if err != nil || report.Status != "fail" || report.CompletePairs != 0 || report.Pairs[0].Arms[2].Reason != "local_gateway_failure" {
		t.Fatalf("candidate failure must block release even with an incomplete pair: %+v, %v", report, err)
	}
}

func TestPairedDoesNotVerifyRouteFromResponseBody(t *testing.T) {
	row := &armLedger{
		terminal: &pairedEvent{Outcome: "direct_hit"},
		requests: []pairedEvent{{Operation: "main", Status: 200, Provider: "p", Model: "m"}},
	}
	arm := summarizeArm("candidate", row, nil, "p", "m")
	if arm.Outcome != "invalid" {
		t.Fatalf("response-body model without an observed route passed: %+v", arm)
	}
}

func TestPairedCountsDownstreamAndLocalFailuresWithoutChangingProviderUsage(t *testing.T) {
	input, output, zero, rate := int64(10), int64(2), int64(0), 1.0
	ttft := 100.0
	row := &armLedger{
		terminal: &pairedEvent{Outcome: "miss"},
		requests: []pairedEvent{
			{Operation: "main", Status: 200, Provider: "p", Model: "m", RouteModel: "m", DownstreamErr: true, TTFT: &ttft,
				Tokens: PairedTokens{&input, &zero, &zero, &output}},
			{Operation: "local:responses", Status: 502, ResponseStatus: "failed"},
		},
	}
	arm := summarizeArm("candidate", row, PairedPrices{"p": {"m": {&rate, nil, nil, &rate}}}, "p", "m")
	if arm.Requests != 2 || arm.FailedRequests != 2 || arm.BillableRequests != 1 || arm.TTFTSamples != 0 ||
		arm.CostUSD == nil || math.Abs(*arm.CostUSD-0.000012) > 1e-9 {
		t.Fatalf("unexpected failure, latency, or billable usage accounting: %+v", arm)
	}
}
