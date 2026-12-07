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
	Groups      int
	RunLive     bool
	FromFile    string
	CommitSHA   string
	ExtraArgs   []string
}

// CacheGateReport holds structured metrics parsed from fold_cache.py JSONL events.
type CacheGateReport struct {
	Suite          string            `json:"suite"`
	GeneratedAt    time.Time         `json:"generatedAt"`
	CommitSHA      string            `json:"commitSha,omitempty"`
	ExitCode       int               `json:"exitCode"`
	Outcome        string            `json:"outcome"` // "pass", "fail", "inconclusive", "invalid"
	Passed         bool              `json:"passed"`
	Score          float64           `json:"score"`
	GroupsPassed   int               `json:"groupsPassed"`
	GroupsTotal    int               `json:"groupsTotal"`
	ReductionPct   float64           `json:"reductionPct,omitempty"`
	StableUncached float64           `json:"stableUncached,omitempty"`
	EventsCount    int               `json:"eventsCount"`
	Summary        string            `json:"summary"`
	GroupDetails   []json.RawMessage `json:"groupDetails,omitempty"`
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
	if cfg.ScriptPath == "" || cfg.GatewayBin == "" || cfg.ProxyURL == "" || cfg.Model == "" {
		return nil, errors.New("script, gateway binary, proxy URL, and model are required to execute live cache gate")
	}

	args := []string{
		cfg.ScriptPath,
		"--gateway", cfg.GatewayBin,
		"--proxy", cfg.ProxyURL,
		"--model", cfg.Model,
	}
	if cfg.Provider != "" {
		args = append(args, "--provider", cfg.Provider)
	}
	if cfg.Groups > 0 {
		args = append(args, "--groups", fmt.Sprintf("%d", cfg.Groups))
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

// ParseCacheGateOutput parses JSONL output emitted by experiments/fold_cache.py.
// If exitCode < 0, outcome is inferred from parsed group/summary events.
func ParseCacheGateOutput(raw []byte, suite, commitSHA string, exitCode int) (*CacheGateReport, error) {
	rep := &CacheGateReport{
		Suite:       suite,
		GeneratedAt: time.Now().UTC(),
		CommitSHA:   commitSHA,
		ExitCode:    exitCode,
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 32<<10), 2<<20)
	var redSum, stableSum float64
	var redN, stableN int
	var summaryPassed *bool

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

		event, _ := obj["event"].(string)
		switch event {
		case "group", "group_result":
			rep.GroupsTotal++
			if ok, _ := obj["passed"].(bool); ok {
				rep.GroupsPassed++
			}
			if v, ok := asFloat(obj["input_reduction_pct"]); ok {
				redSum += v
				redN++
			} else if v, ok := asFloat(obj["reduction_pct"]); ok {
				redSum += v
				redN++
			}
			if v, ok := asFloat(obj["folded_stable_uncached_median"]); ok {
				stableSum += v
				stableN++
			} else if v, ok := asFloat(obj["stable_uncached_median"]); ok {
				stableSum += v
				stableN++
			}
			cp := append(json.RawMessage(nil), line...)
			rep.GroupDetails = append(rep.GroupDetails, cp)
		case "summary", "result", "verdict":
			if ok, has := obj["passed"].(bool); has {
				summaryPassed = &ok
			}
			if v, ok := asFloat(obj["groups_passed"]); ok {
				rep.GroupsPassed = int(v)
			}
			if v, ok := asFloat(obj["groups_total"]); ok {
				rep.GroupsTotal = int(v)
			}
			if v, ok := asFloat(obj["reduction_pct"]); ok {
				rep.ReductionPct = v
			}
			if v, ok := asFloat(obj["stable_uncached_median"]); ok {
				rep.StableUncached = v
			}
		}
	}

	if rep.ReductionPct == 0 && redN > 0 {
		rep.ReductionPct = redSum / float64(redN)
	}
	if rep.StableUncached == 0 && stableN > 0 {
		rep.StableUncached = stableSum / float64(stableN)
	}

	// Determine outcome from exit code (fold_cache.py contract: 0=pass, 1=fail, 2=inconclusive, 3=invalid)
	switch {
	case exitCode == 0:
		rep.Outcome = "pass"
		rep.Passed = true
	case exitCode == 1:
		rep.Outcome = "fail"
		rep.Passed = false
	case exitCode == 2:
		rep.Outcome = "inconclusive"
		rep.Passed = false
	case exitCode >= 3:
		rep.Outcome = "invalid"
		rep.Passed = false
	default:
		// Imported from file without exit code: infer from summary or group majority.
		if summaryPassed != nil {
			rep.Passed = *summaryPassed
		} else if rep.GroupsTotal > 0 {
			rep.Passed = rep.GroupsPassed*2 >= rep.GroupsTotal && rep.GroupsPassed > 0
		}
		if rep.Passed {
			rep.Outcome = "pass"
			rep.ExitCode = 0
		} else {
			rep.Outcome = "fail"
			rep.ExitCode = 1
		}
	}

	if rep.GroupsTotal > 0 {
		rep.Score = float64(rep.GroupsPassed) / float64(rep.GroupsTotal) * 100.0
	} else if rep.Passed {
		rep.Score = 100.0
	}

	rep.Summary = fmt.Sprintf("outcome=%s · groups=%d/%d · reduction=%.1f%% · stable_uncached=%.0f",
		rep.Outcome, rep.GroupsPassed, rep.GroupsTotal, rep.ReductionPct, rep.StableUncached)
	return rep, nil
}

func (r *CacheGateReport) ToEvalRun() EvalRun {
	raw, _ := json.Marshal(r)
	return EvalRun{
		CreatedAt:  r.GeneratedAt,
		Kind:       "l3_cache_gate",
		Suite:      r.Suite,
		CommitSHA:  r.CommitSHA,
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
