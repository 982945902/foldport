package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"foldport/internal/eval"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "online":
		runOnline(args)
	case "replay":
		runReplay(args)
	case "quality":
		runQuality(args)
	case "gate":
		runGate(args)
	case "paired":
		os.Exit(runPaired(args))
	case "record-run":
		runRecordRun(args)
	case "history":
		runHistory(args)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `foldport-eval — Foldport systematic evaluation CLI (L1 / L2 / L3)

Commands:
  online      L1: Collect online telemetry, run 7-cause cache-bust attribution, save snapshot to eval.sqlite
  replay      L2: Run in-process deterministic golden replay benchmark (zero API cost), optional baseline diff
  quality     L3: Run 4-dimension summary quality & source-anchor recall audit on archive.sqlite (zero API cost)
  gate        L3: Run or import the live cache diagnostic and record into eval.sqlite
  paired      L2 + L3: Gate on replay invariants and paired task fidelity, with cost and latency comparisons
  record-run  Record an external L2/L3 evaluation run into eval.sqlite
  history     List recent L1 snapshots and L2/L3 eval runs from eval.sqlite`)
}

func defaultPaths() (stateDir, logPath, magpiePath, ompDir string) {
	home, _ := os.UserHomeDir()
	stateDir = filepath.Join(home, ".local", "share", "foldport", "state")
	if matches, _ := filepath.Glob(filepath.Join(home, ".local", "share", "foldport", "omp-migration.*", "foldport-launch.log")); len(matches) > 0 {
		logPath = matches[0]
	}
	magpiePath = filepath.Join(home, ".config", "magpie", "usage.jsonl")
	ompDir = filepath.Join(home, ".omp", "agent")
	return
}

func detectCommitSHA(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func saveEvalRun(ctx context.Context, stateDir string, run eval.EvalRun) {
	if stateDir == "" {
		return
	}
	store, err := eval.OpenStore(eval.DefaultStorePath(stateDir))
	if err != nil {
		log.Printf("warning: could not open eval store: %v", err)
		return
	}
	defer store.Close()
	if _, err := store.RecordRun(ctx, run); err != nil {
		log.Printf("warning: could not record eval run: %v", err)
	}
}

func runOnline(args []string) {
	defState, defLog, defMagpie, defOMP := defaultPaths()
	fs := flag.NewFlagSet("online", flag.ExitOnError)
	stateDir := fs.String("state", defState, "Foldport state directory")
	logPath := fs.String("log", defLog, "optional Foldport launch log path")
	magpiePath := fs.String("magpie-usage", defMagpie, "optional Magpie usage.jsonl path")
	ompDir := fs.String("omp-agent", defOMP, "optional OMP agent directory")
	window := fs.Duration("window", 24*time.Hour, "evaluation lookback window (e.g. 3h, 24h, 72h)")
	format := fs.String("format", "markdown", "output format: markdown or json")
	save := fs.Bool("save", true, "persist snapshot and attributed cache busts into <state>/eval.sqlite")
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	report, err := eval.Evaluate(ctx, eval.Config{
		StateDir:        *stateDir,
		LogPath:         *logPath,
		MagpieUsagePath: *magpiePath,
		OMPDir:          *ompDir,
		Window:          *window,
	})
	if err != nil {
		log.Fatalf("evaluate online: %v", err)
	}

	if *save && *stateDir != "" {
		store, err := eval.OpenStore(eval.DefaultStorePath(*stateDir))
		if err != nil {
			log.Printf("warning: could not open eval store: %v", err)
		} else {
			if _, err := store.SaveSnapshot(ctx, report); err != nil {
				log.Printf("warning: could not save snapshot: %v", err)
			}
			_ = store.Close()
		}
	}

	switch *format {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			log.Fatal(err)
		}
	default:
		fmt.Print(eval.RenderMarkdown(report))
	}
}

func runReplay(args []string) {
	defState, _, _, _ := defaultPaths()
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	stateDir := fs.String("state", defState, "Foldport state directory for eval.sqlite")
	commit := fs.String("commit", "", "git commit SHA (defaults to current HEAD)")
	baselinePath := fs.String("baseline", "", "optional baseline replay JSON file to diff against")
	format := fs.String("format", "markdown", "output format: markdown or json")
	save := fs.Bool("save", true, "persist L2 replay run into <state>/eval.sqlite")
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	rep, err := eval.RunReplaySuite(ctx, detectCommitSHA(*commit))
	if err != nil {
		log.Fatalf("run L2 replay suite: %v", err)
	}

	var diff *eval.ReplayDiff
	if *baselinePath != "" {
		raw, err := os.ReadFile(*baselinePath)
		if err != nil {
			log.Fatalf("read -baseline: %v", err)
		}
		var base eval.ReplayReport
		if err := json.Unmarshal(raw, &base); err != nil {
			log.Fatalf("parse -baseline: %v", err)
		}
		d := eval.DiffReplayReports(&base, rep)
		diff = &d
	}

	if *save {
		saveEvalRun(ctx, *stateDir, rep.ToEvalRun())
	}

	switch *format {
	case "json":
		out := any(rep)
		if diff != nil {
			out = map[string]any{"report": rep, "diff": diff}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	default:
		fmt.Print(eval.RenderReplayMarkdown(rep, diff))
	}
	if !rep.Passed || (diff != nil && len(diff.Regressions) > 0) {
		os.Exit(1)
	}
}

func runQuality(args []string) {
	defState, _, _, _ := defaultPaths()
	fs := flag.NewFlagSet("quality", flag.ExitOnError)
	stateDir := fs.String("state", defState, "Foldport state directory")
	limit := fs.Int("limit", 60, "max summaries to sample across archive groups")
	passScore := fs.Float64("pass-score", 70, "minimum average quality score to pass (0-100)")
	commit := fs.String("commit", "", "git commit SHA (defaults to current HEAD)")
	format := fs.String("format", "markdown", "output format: markdown or json")
	save := fs.Bool("save", true, "persist L3 quality audit run into <state>/eval.sqlite")
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rep, err := eval.EvaluateSummaryQuality(ctx, eval.QualityConfig{
		StateDir:    *stateDir,
		SampleLimit: *limit,
		PassScore:   *passScore,
		CommitSHA:   detectCommitSHA(*commit),
	})
	if err != nil {
		log.Fatalf("evaluate summary quality: %v", err)
	}
	if *save {
		saveEvalRun(ctx, *stateDir, rep.ToEvalRun())
	}

	switch *format {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	default:
		fmt.Print(eval.RenderQualityMarkdown(rep))
	}
	if rep.Status == "insufficient_data" {
		os.Exit(2)
	}
	if !rep.Passed {
		os.Exit(1)
	}
}

func runGate(args []string) {
	defState, _, _, _ := defaultPaths()
	fs := flag.NewFlagSet("gate", flag.ExitOnError)
	stateDir := fs.String("state", defState, "Foldport state directory for eval.sqlite")
	fromFile := fs.String("from-file", "", "import existing fold_cache.py JSONL output without running live requests")
	script := fs.String("script", "experiments/fold_cache.py", "path to fold_cache.py")
	gatewayBin := fs.String("gateway", "", "path to compiled foldport binary")
	proxyURL := fs.String("proxy", os.Getenv("MAGPIE_BASE_URL"), "upstream proxy URL")
	provider := fs.String("provider", "codex", "provider filter")
	model := fs.String("model", "codex/gpt-6.2-sol", "model route")
	pairs := fs.Int("pairs", 3, "number of fresh session pairs passed to fold_cache.py --pairs")
	stableTurns := fs.Int("stable-turns", 3, "number of measured continuations passed to fold_cache.py --stable-turns")
	runLive := fs.Bool("run-live", false, "explicitly permit sending live model requests")
	commit := fs.String("commit", "", "git commit SHA (defaults to current HEAD)")
	format := fs.String("format", "text", "output format: text or json")
	save := fs.Bool("save", true, "persist L3 cache gate run into <state>/eval.sqlite")
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	rep, err := eval.RunCacheGate(ctx, eval.CacheGateConfig{
		ScriptPath:  *script,
		GatewayBin:  *gatewayBin,
		ProxyURL:    *proxyURL,
		Provider:    *provider,
		Model:       *model,
		Pairs:       *pairs,
		StableTurns: *stableTurns,
		RunLive:     *runLive,
		FromFile:    *fromFile,
		CommitSHA:   detectCommitSHA(*commit),
	})
	if err != nil {
		log.Fatalf("run L3 cache gate: %v", err)
	}
	if *save {
		saveEvalRun(ctx, *stateDir, rep.ToEvalRun())
	}

	if *format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		fmt.Printf("L3 Cache Gate [%s]: %s (score=%.1f)\n", rep.Suite, rep.Summary, rep.Score)
	}
	if !rep.Passed {
		os.Exit(max(1, rep.ExitCode))
	}
}

func runRecordRun(args []string) {
	defState, _, _, _ := defaultPaths()
	fs := flag.NewFlagSet("record-run", flag.ExitOnError)
	stateDir := fs.String("state", defState, "Foldport state directory")
	kind := fs.String("kind", "l3_cache_gate", "run kind: l2_replay, l3_cache_gate, l3_quality")
	suite := fs.String("suite", "", "benchmark or gate suite name (required)")
	commit := fs.String("commit", "", "git commit SHA")
	passed := fs.Bool("passed", false, "whether the run passed gate criteria")
	score := fs.Float64("score", 0, "numeric score (0-100)")
	summary := fs.String("summary", "", "one-line summary")
	detailsFile := fs.String("details-file", "", "optional path to JSON details file")
	fs.Parse(args)

	if *suite == "" {
		log.Fatal("-suite is required")
	}
	details := ""
	if *detailsFile != "" {
		raw, err := os.ReadFile(*detailsFile)
		if err != nil {
			log.Fatalf("read -details-file: %v", err)
		}
		details = string(raw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := eval.OpenStore(eval.DefaultStorePath(*stateDir))
	if err != nil {
		log.Fatalf("open eval store: %v", err)
	}
	defer store.Close()

	id, err := store.RecordRun(ctx, eval.EvalRun{
		Kind:       *kind,
		Suite:      *suite,
		CommitSHA:  detectCommitSHA(*commit),
		Passed:     *passed,
		Score:      *score,
		Summary:    *summary,
		DetailsRaw: details,
	})
	if err != nil {
		log.Fatalf("record run: %v", err)
	}
	fmt.Printf("recorded eval run id=%d kind=%s suite=%s passed=%v score=%.1f\n", id, *kind, *suite, *passed, *score)
}

func runHistory(args []string) {
	defState, _, _, _ := defaultPaths()
	fs := flag.NewFlagSet("history", flag.ExitOnError)
	stateDir := fs.String("state", defState, "Foldport state directory")
	limit := fs.Int("limit", 15, "max rows per table")
	format := fs.String("format", "text", "output format: text or json")
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := eval.OpenStoreReadOnly(eval.DefaultStorePath(*stateDir))
	if err != nil {
		log.Fatalf("open eval store: %v", err)
	}
	defer store.Close()

	snaps, err := store.ListSnapshots(ctx, *limit)
	if err != nil {
		log.Fatalf("list snapshots: %v", err)
	}
	runs, err := store.ListRuns(ctx, *limit)
	if err != nil {
		log.Fatalf("list runs: %v", err)
	}

	if *format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"snapshots": snaps, "runs": runs})
		return
	}

	fmt.Println("=== L1 Online Eval Snapshots ===")
	if len(snaps) == 0 {
		fmt.Println("  (none)")
	}
	for _, s := range snaps {
		fmt.Printf("  #%d %s [%s] score=%d(%s) hit=%.1f%% busts=%d main=$%.2f side=$%.2f netROI=$%.2f\n",
			s.ID, s.GeneratedAt.Local().Format("01-02 15:04"), s.Window,
			s.HealthScore, s.HealthGrade, s.CacheHitRate*100, s.BustCount,
			s.MainSpendUSD, s.SideSpendUSD, s.NetROIUSD)
	}
	fmt.Println("\n=== L2/L3 Eval Runs ===")
	if len(runs) == 0 {
		fmt.Println("  (none)")
	}
	for _, r := range runs {
		status := strings.ToUpper(r.Status)
		if status == "" {
			if r.Passed {
				status = "PASS"
			} else {
				status = "FAIL"
			}
		}
		fmt.Printf("  #%d %s [%s] %s (%s) %s score=%.1f — %s\n",
			r.ID, r.CreatedAt.Local().Format("01-02 15:04"), r.Kind, r.Suite, r.CommitSHA, status, r.Score, r.Summary)
	}
}
