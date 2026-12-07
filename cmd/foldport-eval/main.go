package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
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
	fmt.Fprintln(os.Stderr, `foldport-eval — Foldport systematic evaluation CLI

Commands:
  online      Collect L1 online telemetry, run cache-bust attribution, save to eval.sqlite, and render report
  record-run  Record an L2 offline replay or L3 live gate/quality run into eval.sqlite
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
		CommitSHA:  *commit,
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
		status := "FAIL"
		if r.Passed {
			status = "PASS"
		}
		fmt.Printf("  #%d %s [%s] %s (%s) %s score=%.1f — %s\n",
			r.ID, r.CreatedAt.Local().Format("01-02 15:04"), r.Kind, r.Suite, r.CommitSHA, status, r.Score, r.Summary)
	}
}
