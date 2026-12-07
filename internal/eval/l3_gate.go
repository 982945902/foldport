package eval

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// CacheGateConfig configures running or importing experiments/fold_cache.py.
type CacheGateConfig struct {
	ScriptPath  string
	GatewayBin  string
	ProxyURL    string
	Provider    string
	Model       string
	Pairs       int
	StableTurns int
	TimeoutSec  int
	RunLive     bool
	FromFile    string
	CommitSHA   string
	ExtraArgs   []string
}

// CacheGatePair holds one parsed pair line from experiments/fold_cache.py.
type CacheGatePair struct {
	Pair                        int     `json:"pair"`
	Passed                      bool    `json:"passed"`
	MedianInputSavings          float64 `json:"medianInputSavings"`
	ControlFirstUncached        float64 `json:"controlFirstUncached"`
	FoldedFirstUncached         float64 `json:"foldedFirstUncached"`
	MedianControlStableUncached float64 `json:"medianControlStableUncached"`
	MedianFoldedStableUncached  float64 `json:"medianFoldedStableUncached"`
}

// CacheGateReport holds structured metrics parsed from experiments/fold_cache.py JSONL output.
type CacheGateReport struct {
	Suite          string          `json:"suite"`
	GeneratedAt    time.Time       `json:"generatedAt"`
	CommitSHA      string          `json:"commitSha,omitempty"`
	ExitCode       int             `json:"exitCode"`
	Outcome        string          `json:"outcome"` // "pass", "measured-failure", "missing-report", "invalid-experiment"
	Reason         string          `json:"reason,omitempty"`
	Passed         bool            `json:"passed"`
	Score          float64         `json:"score"`
	PairsPassed    int             `json:"pairsPassed"`
	PairsTotal     int             `json:"pairsTotal"`
	ReductionPct     float64         `json:"reductionPct,omitempty"`
	StableUncached   float64         `json:"stableUncached,omitempty"`
	EventsCount      int             `json:"eventsCount"`
	TraceEventsCount int             `json:"traceEventsCount,omitempty"`
	Summary          string          `json:"summary"`
	Pairs            []CacheGatePair `json:"pairs,omitempty"`
}

// RunCacheGate either parses a saved fold_cache.py JSONL output file or executes
// experiments/fold_cache.py directly when FromFile is empty.
func RunCacheGate(ctx context.Context, cfg CacheGateConfig) (*CacheGateReport, error) {
	suite := cfg.Model
	if suite == "" {
		suite = "fold_cache"
	}
	if cfg.FromFile != "" {
		raw, err := os.ReadFile(cfg.FromFile)
		if err != nil {
			return nil, fmt.Errorf("read gate output file: %w", err)
		}
		return ParseCacheGateOutput(raw, suite, cfg.CommitSHA, -1)
	}
	if cfg.ScriptPath == "" || cfg.GatewayBin == "" || cfg.ProxyURL == "" || cfg.Provider == "" || cfg.Model == "" {
		return nil, errors.New("script, gateway binary, proxy URL, provider, and model are required to execute live cache gate")
	}

	args := []string{
		cfg.ScriptPath,
		"--gateway", cfg.GatewayBin,
		"--proxy", cfg.ProxyURL,
		"--provider", cfg.Provider,
		"--model", cfg.Model,
	}
	if cfg.Pairs > 0 {
		args = append(args, "--pairs", fmt.Sprintf("%d", cfg.Pairs))
	}
	if cfg.StableTurns > 0 {
		args = append(args, "--stable-turns", fmt.Sprintf("%d", cfg.StableTurns))
	}
	if cfg.TimeoutSec > 0 {
		args = append(args, "--timeout", fmt.Sprintf("%d", cfg.TimeoutSec))
	}
	if cfg.RunLive {
		args = append(args, "--run-live")
	}
	args = append(args, cfg.ExtraArgs...)

	cmd := exec.CommandContext(ctx, "python3", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, fmt.Errorf("run fold_cache.py: %w (%s)", err, strings.TrimSpace(stderr.String()))
		}
	}
	return ParseCacheGateOutput(stdout.Bytes(), suite, cfg.CommitSHA, exitCode)
}

// ParseCacheGateOutput parses native JSONL lines emitted by experiments/fold_cache.py:
//   {"pair":1,"passed":true,"median_input_savings":0.25,"control_first_uncached":32000,...}
//   {"status":"pass"|"measured-failure","passing_pairs":2,"total_pairs":3}
//   {"status":"missing-report"|"invalid-experiment","reason":"..."}
//
// Enforces completeness and consistency between pair detail records and terminal status counts,
// rejects empty/truncated/conflicting evidence as invalid-experiment, and preserves fold_cache.py's
// >= ceil(2*N/3) passing-pairs gate threshold.
func ParseCacheGateOutput(raw []byte, suite, commitSHA string, exitCode int) (*CacheGateReport, error) {
	rep := &CacheGateReport{
		Suite:       suite,
		GeneratedAt: time.Now().UTC(),
		CommitSHA:   commitSHA,
		ExitCode:    exitCode,
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 32<<10), 2<<20)

	var savingsVals []float64
	var stableVals []float64
	var statusFromStream string
	var streamPassing, streamTotal int
	var hasStreamPassing, hasStreamTotal bool
	seenPairs := make(map[int]bool)
	duplicatePair := false
	invalidPairNum := false

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		rep.EventsCount++

		// Distinguish per-request telemetry trace lines (fold_cache.py:205, carrying arm & stage)
		// from per-pair summary lines (fold_cache.py:310, carrying pair & passed).
		if pairVal, hasPair := obj["pair"]; hasPair {
			arm, hasArm := obj["arm"].(string)
			stage, hasStage := obj["stage"].(string)
			_, hasPassedKey := obj["passed"]
			if hasArm && arm != "" && hasStage && stage != "" && !hasPassedKey {
				rep.TraceEventsCount++
				continue
			}

			pairNum, okNum := asIntStrict(pairVal)
			if !okNum || pairNum <= 0 {
				invalidPairNum = true
				continue
			}
			if seenPairs[pairNum] {
				duplicatePair = true
			}
			seenPairs[pairNum] = true

			passed, hasPassed := obj["passed"].(bool)
			if !hasPassed {
				invalidPairNum = true
				continue
			}
			sav, hasSav := asFloat(obj["median_input_savings"])
			ctrlFirst, _ := asFloat(obj["control_first_uncached"])
			foldFirst, _ := asFloat(obj["folded_first_uncached"])
			ctrlStable, _ := asFloat(obj["median_control_stable_uncached"])
			foldStable, hasFoldStable := asFloat(obj["median_folded_stable_uncached"])

			rep.Pairs = append(rep.Pairs, CacheGatePair{
				Pair:                        pairNum,
				Passed:                      passed,
				MedianInputSavings:          sav,
				ControlFirstUncached:        ctrlFirst,
				FoldedFirstUncached:         foldFirst,
				MedianControlStableUncached: ctrlStable,
				MedianFoldedStableUncached:  foldStable,
			})
			rep.PairsTotal++
			if passed {
				rep.PairsPassed++
			}
			if hasSav {
				savingsVals = append(savingsVals, sav*100.0)
			}
			if hasFoldStable {
				stableVals = append(stableVals, foldStable)
			}
			continue
		}

		// Terminal status record: {"status": "pass"|"measured-failure"|"missing-report"|"invalid-experiment", ...}
		if st, ok := obj["status"].(string); ok && st != "" {
			statusFromStream = st
			if reason, ok := obj["reason"].(string); ok {
				rep.Reason = reason
			}
			if pVal, ok := obj["passing_pairs"]; ok {
				if v, okInt := asIntStrict(pVal); okInt {
					streamPassing = v
					hasStreamPassing = true
				}
			}
			if tVal, ok := obj["total_pairs"]; ok {
				if v, okInt := asIntStrict(tVal); okInt {
					streamTotal = v
					hasStreamTotal = true
				}
			}
		}
	}

	if len(savingsVals) > 0 {
		rep.ReductionPct = medianFloat(savingsVals)
	}
	if len(stableVals) > 0 {
		rep.StableUncached = medianFloat(stableVals)
	}

	markInvalid := func(reason string) {
		rep.Outcome = "invalid-experiment"
		rep.Passed = false
		rep.Score = 0
		if rep.Reason == "" {
			rep.Reason = reason
		}
		if rep.ExitCode < 0 || rep.ExitCode == 0 {
			rep.ExitCode = 3
		}
	}

	// Explicit missing-report / invalid-experiment outcomes from stream or exit code.
	if statusFromStream == "missing-report" || exitCode == 2 {
		rep.Outcome = "missing-report"
		rep.Passed = false
		rep.Score = 0
		if rep.ExitCode < 0 {
			rep.ExitCode = 2
		}
		finalizeGateSummary(rep)
		return rep, nil
	}
	if statusFromStream == "invalid-experiment" || exitCode >= 3 {
		markInvalid("experiment marked invalid")
		finalizeGateSummary(rep)
		return rep, nil
	}
	if invalidPairNum || duplicatePair {
		markInvalid("malformed or duplicate pair measurement record")
		finalizeGateSummary(rep)
		return rep, nil
	}

	// Validate completeness and consistency of pair details vs terminal counts.
	observedTotal := len(rep.Pairs)
	observedPassed := rep.PairsPassed

	if observedTotal == 0 {
		markInvalid("missing pair measurement records (0 pairs observed)")
		finalizeGateSummary(rep)
		return rep, nil
	}
	if statusFromStream != "pass" && statusFromStream != "measured-failure" {
		if statusFromStream == "" {
			markInvalid("missing terminal status record (truncated gate output)")
		} else {
			markInvalid(fmt.Sprintf("unrecognized terminal status %q", statusFromStream))
		}
		finalizeGateSummary(rep)
		return rep, nil
	}
	if !hasStreamTotal || !hasStreamPassing {
		markInvalid(fmt.Sprintf("terminal status=%s missing passing_pairs/total_pairs counts", statusFromStream))
		finalizeGateSummary(rep)
		return rep, nil
	}
	if streamTotal <= 0 || streamPassing < 0 || streamPassing > streamTotal {
		markInvalid(fmt.Sprintf("invalid terminal counts passing_pairs=%d total_pairs=%d", streamPassing, streamTotal))
		finalizeGateSummary(rep)
		return rep, nil
	}
	if observedTotal != streamTotal || observedPassed != streamPassing {
		rep.PairsTotal = streamTotal
		rep.PairsPassed = observedPassed
		markInvalid(fmt.Sprintf("incomplete or conflicting pair evidence: observed %d/%d passing pairs, terminal reported %d/%d",
			observedPassed, observedTotal, streamPassing, streamTotal))
		finalizeGateSummary(rep)
		return rep, nil
	}

	// Complete & consistent batch verified; evaluate >= ceil(2*N/3) passing-pairs threshold.
	rep.PairsTotal = observedTotal
	rep.PairsPassed = observedPassed
	meetsTwoThirds := rep.PairsTotal > 0 && rep.PairsPassed >= (2*rep.PairsTotal+2)/3
	rep.Score = float64(rep.PairsPassed) / float64(rep.PairsTotal) * 100.0

	switch {
	case exitCode == 1 || statusFromStream == "measured-failure" || !meetsTwoThirds:
		rep.Outcome = "measured-failure"
		rep.Passed = false
		if rep.ExitCode < 0 {
			rep.ExitCode = 1
		}
	default:
		rep.Outcome = "pass"
		rep.Passed = true
		if rep.ExitCode < 0 {
			rep.ExitCode = 0
		}
	}

	finalizeGateSummary(rep)
	return rep, nil
}

func finalizeGateSummary(rep *CacheGateReport) {
	if rep.Reason != "" {
		rep.Summary = fmt.Sprintf("status=%s · pairs=%d/%d · reason=%s", rep.Outcome, rep.PairsPassed, rep.PairsTotal, rep.Reason)
		return
	}
	rep.Summary = fmt.Sprintf("status=%s · pairs=%d/%d · median_savings=%.1f%% · folded_stable_uncached=%.0f",
		rep.Outcome, rep.PairsPassed, rep.PairsTotal, rep.ReductionPct, rep.StableUncached)
}

func (r *CacheGateReport) ToEvalRun() EvalRun {
	raw, _ := json.Marshal(r)
	return EvalRun{
		CreatedAt:  r.GeneratedAt,
		Kind:       "l3_cache_gate",
		Suite:      r.Suite,
		CommitSHA:  r.CommitSHA,
		Status:     r.Outcome,
		Passed:     r.Passed,
		Score:      r.Score,
		Summary:    r.Summary,
		DetailsRaw: string(raw),
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func asIntStrict(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if float64(int(x)) == x {
			return int(x), true
		}
		return 0, false
	case int:
		return x, true
	case int64:
		return int(x), true
	default:
		return 0, false
	}
}
