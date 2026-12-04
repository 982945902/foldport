package promptstats

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
)

const savingsSchema = `CREATE TABLE IF NOT EXISTS prompt_savings (
	storage_group TEXT NOT NULL,
	session TEXT NOT NULL,
	first_saved_tokens INTEGER NOT NULL,
	replay_saved_tokens INTEGER NOT NULL,
	PRIMARY KEY (storage_group, session)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS prompt_replacement_seen (
	storage_group TEXT NOT NULL,
	session TEXT NOT NULL,
	lineage TEXT NOT NULL,
	kind TEXT NOT NULL,
	fingerprint BLOB NOT NULL,
	original_weight INTEGER NOT NULL,
	replacement_weight INTEGER NOT NULL,
	PRIMARY KEY (storage_group, session, lineage, kind, fingerprint)
) WITHOUT ROWID;`

// SavingsAttribution splits estimated savings using prior successful sends in a lineage.
type SavingsAttribution struct {
	FirstSavedTokens  int64 `json:"firstSavedTokens"`
	ReplaySavedTokens int64 `json:"replaySavedTokens"`
}

var replacementKinds = [...]string{historyReplacement: "history", pointerReplacement: "pointer"}

func (t *Trace) attribute(ctx context.Context, tx *sql.Tx, group, session string) (SavingsAttribution, error) {
	var attribution SavingsAttribution
	if len(t.emitted) == 0 {
		return attribution, nil
	}
	compare := func(a, b replacement) int {
		if order := cmp.Compare(a.kind, b.kind); order != 0 {
			return order
		}
		return bytes.Compare(a.digest[:], b.digest[:])
	}
	// Group repeated occurrences in the same send. All of them share the
	// classification from before this request, and all contribute their savings.
	slices.SortStableFunc(t.emitted, compare)
	claim, err := tx.PrepareContext(ctx, `INSERT INTO prompt_replacement_seen
		(storage_group, session, lineage, kind, fingerprint, original_weight, replacement_weight)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return attribution, err
	}
	defer claim.Close()
	var first, total [len(replacementKinds)]int
	var isFirst bool
	for i, r := range t.emitted {
		if i == 0 || compare(t.emitted[i-1], r) != 0 {
			// Take the digest from the already owned slice for the SQLite BLOB.
			result, err := claim.ExecContext(ctx, group, session, t.lineage,
				replacementKinds[r.kind], t.emitted[i].digest[:], r.weight.original, r.weight.replacement)
			if err != nil {
				return attribution, err
			}
			inserted, err := result.RowsAffected()
			if err != nil {
				return attribution, err
			}
			isFirst = inserted != 0
		}
		delta := r.weight.delta()
		total[r.kind] += delta
		if isFirst {
			first[r.kind] += delta
		}
	}
	for k, weight := range total {
		// Round within each kind so the buckets sum to the legacy estimate.
		firstTokens := Tokens(first[k])
		attribution.FirstSavedTokens += int64(firstTokens)
		attribution.ReplaySavedTokens += int64(Tokens(weight) - firstTokens)
	}
	return attribution, nil
}

func recordSavings(ctx context.Context, tx *sql.Tx, group, session string, snapshot *Snapshot, trace *Trace) error {
	var totals SavingsAttribution
	if trace == nil || trace.lineage == "" {
		err := tx.QueryRowContext(ctx, `SELECT first_saved_tokens, replay_saved_tokens FROM prompt_savings
			WHERE storage_group=? AND session=?`, group, session).Scan(&totals.FirstSavedTokens, &totals.ReplaySavedTokens)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	} else {
		attribution, err := trace.attribute(ctx, tx, group, session)
		if err != nil {
			return err
		}
		snapshot.SavingsAttribution = &attribution
		err = tx.QueryRowContext(ctx, `INSERT INTO prompt_savings
			(storage_group, session, first_saved_tokens, replay_saved_tokens) VALUES (?, ?, ?, ?)
			ON CONFLICT (storage_group, session) DO UPDATE SET
				first_saved_tokens = first_saved_tokens + excluded.first_saved_tokens,
				replay_saved_tokens = replay_saved_tokens + excluded.replay_saved_tokens
			RETURNING first_saved_tokens, replay_saved_tokens`, group, session,
			attribution.FirstSavedTokens, attribution.ReplaySavedTokens).Scan(&totals.FirstSavedTokens, &totals.ReplaySavedTokens)
		if err != nil {
			return err
		}
	}
	snapshot.SavingsAttributionTotals = &totals
	return nil
}
