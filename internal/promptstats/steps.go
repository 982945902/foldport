package promptstats

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
)

const stepsSchema = `CREATE TABLE IF NOT EXISTS prompt_steps (
	storage_group TEXT NOT NULL, session TEXT NOT NULL, at INTEGER NOT NULL,
	request_id TEXT NOT NULL, snapshot BLOB NOT NULL, signals BLOB NOT NULL, detail BLOB,
	PRIMARY KEY (storage_group, session, at, request_id)
) WITHOUT ROWID;`

type Item struct {
	Part    string `json:"part"`
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Source  string `json:"source,omitempty"`
	Tokens  int    `json:"tokens"`
	Bytes   int    `json:"bytes"`
	Hash    string `json:"hash"`
	Preview string `json:"preview,omitempty"`
}

type Detail struct {
	Items     []Item `json:"items"`
	Truncated bool   `json:"truncated,omitempty"`
}

type Signals struct {
	Boundary    string `json:"boundary,omitempty"`
	Change      string `json:"change,omitempty"`
	Retrieval   string `json:"retrieval,omitempty"`
	Replacement string `json:"replacement,omitempty"`
}

type Capture struct {
	ID string
	Signals
	Detail
}

type Step struct {
	Snapshot
	CalibratedTokens   int      `json:"calibratedTokens,omitempty"`
	CalibrationSamples int      `json:"calibrationSamples,omitempty"`
	ID                 string   `json:"id"`
	Events             []string `json:"events,omitempty"`
	Detail             bool     `json:"detail"`
}

type Timeline struct {
	Requests int64  `json:"requests"`
	Steps    []Step `json:"steps"`
}

func writeStep(ctx context.Context, tx *sql.Tx, group, session string, snap Snapshot, body []byte) error {
	c := snap.Capture
	signals, err := json.Marshal(c.Signals)
	if err != nil {
		return err
	}
	detail, err := json.Marshal(c.Detail)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO prompt_steps (storage_group,session,at,request_id,snapshot,signals,detail) VALUES(?,?,?,?,?,?,?)`, group, session, snap.At.UnixNano(), c.ID, body, signals, detail); err != nil {
		return err
	}
	// The start time, not arrival of the terminal event, defines adjacency.
	if _, err = tx.ExecContext(ctx, `UPDATE prompt_steps SET detail=NULL WHERE storage_group=?1 AND session=?2 AND detail IS NOT NULL AND (at,request_id) <=
		(SELECT at,request_id FROM prompt_steps WHERE storage_group=?1 AND session=?2 ORDER BY at DESC,request_id DESC LIMIT 1 OFFSET 32)`, group, session); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM prompt_steps WHERE storage_group=?1 AND session=?2 AND (at,request_id) <=
		(SELECT at,request_id FROM prompt_steps WHERE storage_group=?1 AND session=?2 ORDER BY at DESC,request_id DESC LIMIT 1 OFFSET 256)`, group, session)
	return err
}

func ReadTimeline(ctx context.Context, db *sql.DB, group, session string) (Timeline, error) {
	out := Timeline{Steps: []Step{}}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT requests FROM prompt_metrics WHERE storage_group=? AND session=?),0), EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='prompt_steps')`, group, session).Scan(&out.Requests, &present); err != nil || !present {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT request_id,snapshot,signals,detail IS NOT NULL FROM prompt_steps WHERE storage_group=? AND session=? ORDER BY at,request_id`, group, session)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var prev Signals
	var ratios []float64
	var scratch [9]float64
	for rows.Next() {
		var step Step
		var snap, signal []byte
		var current Signals
		if err := rows.Scan(&step.ID, &snap, &signal, &step.Detail); err != nil {
			return out, err
		}
		if err := json.Unmarshal(snap, &step.Snapshot); err != nil {
			return out, err
		}
		if err := json.Unmarshal(signal, &current); err != nil {
			return out, err
		}
		if n := len(out.Steps); n > 0 {
			last := out.Steps[n-1]
			if step.Model != "" && last.Model != "" && last.Model != step.Model {
				step.Events = append(step.Events, "model")
			}
			if current.Boundary != "" && current.Boundary != prev.Boundary && (current.Change == "compact" || current.Change == "reset") {
				step.Events = append(step.Events, current.Change)
			}
			if current.Retrieval != "" && current.Retrieval != prev.Retrieval {
				step.Events = append(step.Events, "retrieve")
			}
		}
		if step.SavingsAttribution != nil && step.SavingsAttribution.FirstSavedTokens > 0 || step.SavingsAttribution == nil && current.Replacement != "" && current.Replacement != prev.Replacement && step.SavedTokens > 0 {
			step.Events = append(step.Events, "compress")
		}
		if n := len(out.Steps); n > 0 {
			last := out.Steps[n-1]
			if step.Model != last.Model || step.RequestKind != last.RequestKind || current.Boundary != prev.Boundary {
				ratios = ratios[:0]
			}
		}
		if step.Model != "" && step.SentTokens > 0 {
			// Use only earlier wire observations. Keep measured and estimated totals intact.
			if n := len(ratios); n >= 3 {
				ordered := scratch[:n]
				copy(ordered, ratios)
				slices.Sort(ordered)
				sent := float64(step.SentTokens)
				step.CalibrationSamples = n
				median := (sent*ordered[(n-1)/2] + sent*ordered[n/2]) / 2
				step.CalibratedTokens = int(math.Round(math.Nextafter(median, math.Inf(1))))
			}
			if actual := step.ProviderInputTokens; actual != nil && *actual > 0 {
				ratio := float64(*actual) / float64(step.SentTokens)
				if ratio >= 0.25 && ratio <= 4 {
					if len(ratios) == len(scratch) {
						ratios = ratios[:copy(ratios, ratios[1:])]
					}
					ratios = append(ratios, ratio)
				}
			}
		}
		prev = current
		out.Steps = append(out.Steps, step)
	}
	return out, rows.Err()
}

func ReadDetail(ctx context.Context, db *sql.DB, group, session, id string) (Detail, error) {
	var detail Detail
	var data []byte
	if err := db.QueryRowContext(ctx, `SELECT detail FROM prompt_steps WHERE storage_group=? AND session=? AND request_id=? AND detail IS NOT NULL`, group, session, id).Scan(&data); err != nil {
		return detail, err
	}
	err := json.Unmarshal(data, &detail)
	return detail, err
}
