package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"foldport/experiments"
	"foldport/internal/eval"
)

type scenarioFlags []string

func (s *scenarioFlags) String() string { return strings.Join(*s, ",") }
func (s *scenarioFlags) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func runPaired(args []string) int {
	defState, _, _, _ := defaultPaths()
	fs := flag.NewFlagSet("paired", flag.ExitOnError)
	state := fs.String("state", defState, "Foldport state directory for eval.sqlite only")
	fromFile := fs.String("from-file", "", "read a previously recorded JSONL ledger")
	ledger := fs.String("ledger", "", "new JSONL ledger path (required in live mode)")
	script := fs.String("script", "", "override the bundled paired experiment runner")
	runLive := fs.Bool("run-live", false, "permit live model requests")
	current := fs.String("current-gateway", "", "compiled current Foldport binary")
	candidate := fs.String("candidate-gateway", "", "compiled candidate Foldport binary")
	currentConfig := fs.String("current-config", "", "current gateway configuration")
	candidateConfig := fs.String("candidate-config", "", "candidate gateway configuration")
	currentKeys := fs.String("current-key-dir", "", "directory for current config's relative API key paths")
	candidateKeys := fs.String("candidate-key-dir", "", "directory for candidate config's relative API key paths")
	profile := fs.String("profile", "migrated", "Foldport profile in both arms")
	proxy := fs.String("proxy", os.Getenv("MAGPIE_BASE_URL"), "explicit experiment upstream URL")
	provider := fs.String("provider", "", "required actual main provider")
	model := fs.String("model", "", "required pinned main model route")
	pairs := fs.Int("pairs", 1, "independent pairs per selected scenario")
	timeout := fs.Int("timeout", 90, "per-request timeout in seconds")
	pricesPath := fs.String("prices", "", "optional JSON with verified USD-per-million rates by exact provider and served model")
	commit := fs.String("commit", "", "candidate commit SHA")
	save := fs.Bool("save", true, "persist verdict and pair summaries to eval.sqlite")
	var scenarios scenarioFlags
	fs.Var(&scenarios, "scenario", "restrict to one scenario; repeat to select several")
	fs.Parse(args)
	if fs.NArg() != 0 || (*fromFile != "") == *runLive {
		log.Print("paired requires exactly one of -from-file or -run-live")
		return 2
	}
	if *runLive && (*ledger == "" || *current == "" || *candidate == "" || *currentConfig == "" || *candidateConfig == "" ||
		*proxy == "" || *provider == "" || *model == "" || *pairs < 1 || *pairs > 1000 || *timeout < 1) {
		log.Print("live paired evaluation requires -ledger, both gateways and configs, -proxy, -provider, -model, and positive limits")
		return 2
	}
	var prices eval.PairedPrices
	if *pricesPath != "" {
		raw, err := os.ReadFile(*pricesPath)
		if err == nil {
			err = json.Unmarshal(raw, &prices)
		}
		if err != nil {
			log.Printf("read -prices: %v", err)
			return 2
		}
	}
	if err := prices.Validate(); err != nil {
		log.Printf("read -prices: %v", err)
		return 2
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	sha := detectCommitSHA(*commit)
	replay, err := eval.RunReplaySuite(ctx, sha)
	if err != nil {
		log.Printf("run L2 replay: %v", err)
		return 2
	}
	if *runLive && !replay.Passed {
		log.Print("L2 replay failed; live requests were skipped")
		if *save {
			saveEvalRun(ctx, *state, replay.ToEvalRun())
		}
		fmt.Print(eval.RenderReplayMarkdown(replay, nil))
		return 1
	}
	if *runLive {
		runnerArgs := []string{*script, "--current-gateway", *current, "--candidate-gateway", *candidate,
			"--current-config", *currentConfig, "--candidate-config", *candidateConfig, "--profile", *profile,
			"--proxy", *proxy, "--provider", *provider, "--model", *model, "--pairs", strconv.Itoa(*pairs), "--timeout", strconv.Itoa(*timeout)}
		if *currentKeys != "" {
			runnerArgs = append(runnerArgs, "--current-key-dir", *currentKeys)
		}
		if *candidateKeys != "" {
			runnerArgs = append(runnerArgs, "--candidate-key-dir", *candidateKeys)
		}
		for _, scenario := range scenarios {
			runnerArgs = append(runnerArgs, "--scenario", scenario)
		}
		if err := recordPairedLedger(ctx, *ledger, runnerArgs); err != nil {
			log.Printf("run paired experiment: %v", err)
			return 2
		}
		*fromFile = *ledger
	}
	input, err := os.Open(*fromFile)
	if err != nil {
		log.Printf("open paired ledger: %v", err)
		return 2
	}
	defer input.Close()
	report, err := eval.ParsePairedLedger(input, prices, replay, sha)
	if err != nil {
		log.Printf("read paired ledger: %v", err)
		return 2
	}
	if *save {
		saveEvalRun(ctx, *state, report.ToEvalRun())
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		log.Printf("write paired report: %v", err)
		return 2
	}
	switch report.Status {
	case "pass":
		return 0
	case "fail":
		return 1
	default:
		return 2
	}
}

func recordPairedLedger(ctx context.Context, path string, args []string) error {
	if args[0] == "" {
		dir, err := os.MkdirTemp("", "foldport-eval-runner-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		for _, name := range []string{"fold_paired.py", "paired_transport.py", "fold_cache.py"} {
			data, err := experiments.Paired.ReadFile(name)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
				return err
			}
		}
		args[0] = filepath.Join(dir, "fold_paired.py")
	}
	ledger, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "python3", args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 12 * time.Second
	cmd.Stdout, cmd.Stderr, cmd.Stdin = ledger, os.Stderr, nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	runErr := cmd.Run()
	if ctx.Err() != nil && cmd.Process != nil {
		// Python normally unwinds and stops the gateway on SIGINT. Sweep its
		// private group as well if it was stuck and killed by WaitDelay.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return errors.Join(runErr, ledger.Close())
}
