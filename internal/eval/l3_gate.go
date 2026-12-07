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
	ReductionPct   float64         `json:"reductionPct,omitempty"`
	StableUncached float64         `json:"stableUncached,omitempty"`
	EventsCount    int             `json:"eventsCount"`
	Summary        string          `json:"summary"`
	Pairs          []CacheGatePair `json:"pairs,omitempty"`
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
// Preserves fold_cache.py's >= ceil(2*N/3) passing-pairs gate threshold.
// If exitCode < 0 (offline import), outcome and exit code are inferred from the status & pair lines.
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
	var hasStreamCounts bool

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

		// Pair measurement record: {"pair": <int>, "passed": <bool>, ...}
		if pairNum, ok := asFloat(obj["pair"]); ok && pairNum > 0 {
			passed, _ := obj["passed"].(bool)
			sav, hasSav := asFloat(obj["median_input_savings"])
			ctrlFirst, _ := asFloat(obj["control_first_uncached"])
			foldFirst, _ := asFloat(obj["folded_first_uncached"])
			ctrlStable, _ := asFloat(obj["median_control_stable_uncached"])
			foldStable, hasFoldStable := asFloat(obj["median_folded_stable_uncached"])

			rep.Pairs = append(rep.Pairs, CacheGatePair{
				Pair:                        int(pairNum),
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
			pVal, okP := asFloat(obj["passing_pairs"])
			tVal, okT := asFloat(obj["total_pairs"])
			if okP && okT {
				streamPassing = int(pVal)
				streamTotal = int(tVal)
				hasStreamCounts = true
			}
		}
	}

	if hasStreamCounts && rep.PairsTotal == 0 {
		rep.PairsPassed = streamPassing
		rep.PairsTotal = streamTotal
	}
	if len(savingsVals) > 0 {
		rep.ReductionPct = medianFloat(savingsVals)
	}
	if len(stableVals) > 0 {
		rep.StableUncached = medianFloat(stableVals)
	}

	// Evaluate >= 2/3 threshold matching fold_cache.py line 313: passing >= (2*total + 2) / 3.
	meetsTwoThirds := rep.PairsTotal > 0 && rep.PairsPassed >= (2*rep.PairsTotal+2)/3

	switch statusFromStream {
	case "pass":
		if rep.PairsTotal > 0 && !meetsTwoThirds {
			rep.Outcome = "measured-failure"
			rep.Passed = false
			if rep.ExitCode < 0 {
				rep.ExitCode = 1
			}
		} else {
			rep.Outcome = "pass"
			rep.Passed = true
			if rep.ExitCode < 0 {
				rep.ExitCode = 0
			}
		}
	case "measured-failure":
		rep.Outcome = "measured-failure"
		rep.Passed = false
		if rep.ExitCode < 0 {
			rep.ExitCode = 1
		}
	case "missing-report":
		rep.Outcome = "missing-report"
		rep.Passed = false
		if rep.ExitCode < 0 {
			rep.ExitCode = 2
		}
	case "invalid-experiment":
		rep.Outcome = "invalid-experiment"
		rep.Passed = false
		if rep.ExitCode < 0 {
			rep.ExitCode = 3
		}
	default:
		// Fallback when status line is absent: use process exit code or inferred pair counts.
		switch {
		case exitCode == 2:
			rep.Outcome = "missing-report"
			rep.Passed = false
		case exitCode >= 3:
			rep.Outcome = "invalid-experiment"
			rep.Passed = false
		case exitCode == 1:
			rep.Outcome = "measured-failure"
			rep.Passed = false
		case rep.PairsTotal > 0:
			if meetsTwoThirds {
				rep.Outcome = "pass"
				rep.Passed = true
				if rep.ExitCode < 0 {
					rep.ExitCode = 0
				}
			} else {
				rep.Outcome = "measured-failure"
				rep.Passed = false
				if rep.ExitCode < 0 {
					rep.ExitCode = 1
				}
			}
		default:
			rep.Outcome = "invalid-experiment"
			rep.Passed = false
			if rep.Reason == "" {
				rep.Reason = "no valid pair or status records found in fold_cache.py output"
			}
			if rep.ExitCode < 0 {
				rep.ExitCode = 3
			}
		}
	}

	// Process exit code overrides stream if subprocess reported a failure/inconclusive/invalid status.
	if exitCode == 1 && rep.Passed {
		rep.Outcome = "measured-failure"
		rep.Passed = false
	} else if exitCode == 2 {
		rep.Outcome = "missing-report"
		rep.Passed = false
	} else if exitCode >= 3 {
		rep.Outcome = "invalid-experiment"
		rep.Passed = false
	}

	if rep.PairsTotal > 0 {
		rep.Score = float64(rep.PairsPassed) / float64(rep.PairsTotal) * 100.0
	} else {
		rep.Score = 0
	}

	if rep.Reason != "" {
		rep.Summary = fmt.Sprintf("status=%s · pairs=%d/%d · reason=%s", rep.Outcome, rep.PairsPassed, rep.PairsTotal, rep.Reason)
	} else {
		rep.Summary = fmt.Sprintf("status=%s · pairs=%d/%d · median_savings=%.1f%% · folded_stable_uncached=%.0f",
			rep.Outcome, rep.PairsPassed, rep.PairsTotal, rep.ReductionPct, rep.StableUncached)
	}
	return rep, nil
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
