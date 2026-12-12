// Command summaryreplay estimates the cost of presenting stored summaries.
// Runs cut whenever original item positions go backwards. They approximate
// growing histories, not reconstructed requests or proven branch identities.
// Only the temporary store is writable. No text, refs or session IDs are logged.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"foldport/internal/archive"
	"foldport/internal/history"
	"foldport/internal/promptstats"
)

type report struct {
	Budget      int `json:"summary_budget_tokens"`
	Runs        int `json:"ordered_runs"`
	ChangedRuns int `json:"changed_runs"`
	Summaries   int `json:"summaries"`
	Shortened   int `json:"shortened"`
	Before      int `json:"full_est_tokens"`
	After       int `json:"layered_est_tokens"`
	PeakBefore  int `json:"peak_full_est_tokens"`
	PeakAfter   int `json:"peak_layered_est_tokens"`
	Verified    int `json:"verified_full_and_source"`
	ReadAll     int `json:"all_shortened_summaries_read_back_est_tokens"`
}

const tools = `{"tools":[{"type":"function","name":"foldport_retrieve"}]}`

func (r *report) measure(ctx context.Context, src *sql.Tx, dst *archive.Store, session string, views []archive.FoldView) error {
	if len(views) == 0 {
		return nil
	}
	control, err := history.LayerSummaries(ctx, dst, session, views, 0, nil, nil)
	if err != nil {
		return err
	}
	layer, err := history.LayerSummaries(ctx, dst, session, views, r.Budget, []byte(tools), nil)
	if err != nil {
		return err
	}
	var before, after int
	for _, v := range views {
		full, short := control.Message(v), layer.Message(v)
		before += promptstats.Weight(full)
		after += promptstats.Weight(short)
		r.Summaries++
		if bytes.Equal(full, short) {
			continue
		}
		r.Shortened++
		entry, err := dst.Get(ctx, session, layer[v.First].FullRef)
		if err != nil || entry.Kind != "fold" || entry.Text != string(full) || history.SummaryRef(short) != v.Ref || history.SummaryRef(full) != v.Ref {
			return errors.New("summary or source identity lost")
		}
		var original string
		if err := src.QueryRowContext(ctx, `SELECT body FROM archive_entries WHERE session=? AND ref=? AND kind='history_block'`, session, v.Ref).Scan(&original); err != nil {
			return err
		}
		refs, err := dst.PutBatch(ctx, session, []archive.Original{{Kind: history.BlockKind, Text: original}}, 0)
		if err != nil || refs[0] != v.Ref {
			return errors.New("source content hash mismatch")
		}
		source, err := dst.Get(ctx, session, v.Ref)
		if err != nil || source.Text != original || !json.Valid([]byte(source.Text)) {
			return errors.New("original readback failed")
		}
		r.Verified++
		r.ReadAll += promptstats.Tokens(promptstats.Weight(full))
	}
	a, b := promptstats.Tokens(before), promptstats.Tokens(after)
	r.Before += a
	r.After += b
	r.PeakBefore = max(r.PeakBefore, a)
	r.PeakAfter = max(r.PeakAfter, b)
	r.Runs++
	if b < a {
		r.ChangedRuns++
	}
	return nil
}

func (r *report) replay(path, session string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute), RawQuery: "mode=ro&_query_only=1"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	dir, err := os.MkdirTemp("", "summaryreplay-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	store, err := archive.Open(filepath.Join(dir, "replay.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT s.ref,s.topic,s.summary,
		CAST(substr(s.start_ref,2,instr(s.start_ref,'_')-2) AS INTEGER),
		CAST(substr(s.end_ref,2,instr(s.end_ref,'_')-2) AS INTEGER)
		FROM history_summaries s JOIN archive_entries e ON s.session=e.session AND s.ref=e.ref
		WHERE s.session=? AND e.kind='history_block' AND e.expires IS NULL AND NOT EXISTS (
		 SELECT 1 FROM history_pending_folds p WHERE p.session=s.session AND p.start_ref=s.start_ref AND p.end_ref=s.end_ref)
		ORDER BY s.rowid`, session)
	if err != nil {
		return err
	}
	defer rows.Close()
	var run []archive.FoldView
	for rows.Next() {
		var v archive.FoldView
		if err := rows.Scan(&v.Ref, &v.Topic, &v.Summary, &v.First, &v.Past); err != nil {
			return err
		}
		v.First--
		if v.First < 0 || v.Past <= v.First {
			return errors.New("invalid fold positions")
		}
		if len(run) > 0 && run[len(run)-1].Past > v.First {
			if err := r.measure(ctx, tx, store, session, run); err != nil {
				return err
			}
			run = run[:0]
		}
		run = append(run, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(run) == 0 {
		return errors.New("no active permanent summaries")
	}
	return r.measure(ctx, tx, store, session, run)
}

func main() {
	var r report
	flag.IntVar(&r.Budget, "budget", 4096, "target summary tokens per ordered run")
	flag.Parse()
	if flag.NArg() != 2 || r.Budget < 1 {
		fmt.Fprintln(os.Stderr, "usage: summaryreplay [-budget tokens] archive.sqlite session-id")
		os.Exit(2)
	}
	if err := r.replay(flag.Arg(0), flag.Arg(1)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		os.Exit(1)
	}
}
