package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"foldport/internal/eval"
)

const evalCacheTTL = 30 * time.Second

type evalCacheEntry struct {
	at     time.Time
	report *eval.Report
}

type evalAPIResponse struct {
	Report  *eval.Report           `json:"report"`
	History []eval.SnapshotSummary `json:"history"`
}

func (d *dashboard) evalConfig(window time.Duration) eval.Config {
	logPath := d.evalLog
	if logPath == "" && d.state != "" {
		base := filepath.Dir(d.state)
		if matches, _ := filepath.Glob(filepath.Join(base, "omp-migration.*", "foldport-launch.log")); len(matches) > 0 {
			logPath = matches[0]
		}
	}
	if strings.EqualFold(logPath, "none") {
		logPath = ""
	}

	magpiePath := d.magpieUsage
	if magpiePath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cand := filepath.Join(home, ".config", "magpie", "usage.jsonl")
			if _, err := os.Stat(cand); err == nil {
				magpiePath = cand
			}
		}
	}
	if strings.EqualFold(magpiePath, "none") {
		magpiePath = ""
	}

	return eval.Config{
		StateDir:        d.state,
		LogPath:         logPath,
		MagpieUsagePath: magpiePath,
		OMPDir:          d.omp,
		Window:          window,
	}
}

func parseEvalWindow(raw string) (time.Duration, string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "3h":
		return 3 * time.Hour, "3h"
	case "6h":
		return 6 * time.Hour, "6h"
	case "72h", "3d":
		return 72 * time.Hour, "72h"
	default:
		return 24 * time.Hour, "24h"
	}
}

func (d *dashboard) serveEval(w http.ResponseWriter, r *http.Request) {
	dur, key := parseEvalWindow(r.URL.Query().Get("window"))
	report, err := d.getEvalReport(r.Context(), dur, key, false)
	if err != nil {
		log.Printf("dashboard eval (%s): %v", key, err)
		http.Error(w, "eval report unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, evalAPIResponse{
		Report:  report,
		History: d.readEvalHistory(r.Context()),
	})
}

func (d *dashboard) serveEvalRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "http://"+r.Host {
		http.Error(w, "same-origin request required", http.StatusForbidden)
		return
	}
	dur, key := parseEvalWindow(r.URL.Query().Get("window"))
	report, err := d.getEvalReport(r.Context(), dur, key, true)
	if err != nil {
		log.Printf("dashboard eval refresh (%s): %v", key, err)
		http.Error(w, "eval refresh failed", http.StatusInternalServerError)
		return
	}
	if d.state != "" {
		if store, err := eval.OpenStore(eval.DefaultStorePath(d.state)); err == nil {
			if _, err := store.SaveSnapshot(r.Context(), report); err != nil {
				log.Printf("dashboard eval save snapshot: %v", err)
			}
			_ = store.Close()
		}
	}
	writeJSON(w, evalAPIResponse{
		Report:  report,
		History: d.readEvalHistory(r.Context()),
	})
}

func (d *dashboard) getEvalReport(ctx context.Context, window time.Duration, key string, force bool) (*eval.Report, error) {
	if !force {
		d.evalMu.Lock()
		entry, ok := d.evalCache[key]
		d.evalMu.Unlock()
		if ok && time.Since(entry.at) < evalCacheTTL && entry.report != nil {
			return entry.report, nil
		}
	}
	evalCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	report, err := eval.Evaluate(evalCtx, d.evalConfig(window))
	if err != nil {
		return nil, err
	}
	d.evalMu.Lock()
	if d.evalCache == nil {
		d.evalCache = make(map[string]evalCacheEntry)
	}
	d.evalCache[key] = evalCacheEntry{at: time.Now(), report: report}
	d.evalMu.Unlock()
	return report, nil
}

func (d *dashboard) readEvalHistory(ctx context.Context) []eval.SnapshotSummary {
	if d.state == "" {
		return []eval.SnapshotSummary{}
	}
	store, err := eval.OpenStoreReadOnly(eval.DefaultStorePath(d.state))
	if err != nil {
		return []eval.SnapshotSummary{}
	}
	defer store.Close()
	snaps, err := store.ListSnapshots(ctx, 20)
	if err != nil || snaps == nil {
		return []eval.SnapshotSummary{}
	}
	return snaps
}

func (d *dashboard) serveEvalRunL2(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "http://"+r.Host {
		http.Error(w, "same-origin request required", http.StatusForbidden)
		return
	}
	runCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	rep, err := eval.RunReplaySuite(runCtx, "")
	if err != nil {
		log.Printf("dashboard eval run-l2: %v", err)
		http.Error(w, "L2 replay failed", http.StatusInternalServerError)
		return
	}
	run := rep.ToEvalRun()
	if d.state != "" {
		if store, err := eval.OpenStore(eval.DefaultStorePath(d.state)); err == nil {
			if id, err := store.RecordRun(runCtx, run); err == nil {
				run.ID = id
			}
			_ = store.Close()
		}
		d.invalidateEvalCache()
	}
	writeJSON(w, map[string]any{"run": run, "report": rep})
}

func (d *dashboard) serveEvalRunQuality(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "http://"+r.Host {
		http.Error(w, "same-origin request required", http.StatusForbidden)
		return
	}
	runCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	rep, err := eval.EvaluateSummaryQuality(runCtx, eval.QualityConfig{
		StateDir:    d.state,
		SampleLimit: 60,
	})
	if err != nil {
		log.Printf("dashboard eval run-quality: %v", err)
		http.Error(w, "L3 quality audit failed", http.StatusInternalServerError)
		return
	}
	run := rep.ToEvalRun()
	if d.state != "" {
		if store, err := eval.OpenStore(eval.DefaultStorePath(d.state)); err == nil {
			if id, err := store.RecordRun(runCtx, run); err == nil {
				run.ID = id
			}
			_ = store.Close()
		}
		d.invalidateEvalCache()
	}
	writeJSON(w, map[string]any{"run": run, "report": rep})
}

func (d *dashboard) invalidateEvalCache() {
	d.evalMu.Lock()
	d.evalCache = nil
	d.evalMu.Unlock()
}
