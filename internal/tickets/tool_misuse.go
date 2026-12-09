package tickets

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	toolRecoveryWindow    = 10 * time.Minute
	toolMisuseSource      = "tool_misuse"
	toolMisuseTicketScope = `source = '` + toolMisuseSource + `' AND session = '' AND profile = '' AND storage_group = ''`
)

const toolMisuseSchema = `
CREATE TABLE IF NOT EXISTS tool_misuse_hourly (
    hour INTEGER NOT NULL,
    operation TEXT NOT NULL,
    code TEXT NOT NULL,
    session TEXT NOT NULL,
    last_failure INTEGER NOT NULL,
    failures INTEGER NOT NULL,
    recovered INTEGER NOT NULL DEFAULT 0,
    pending INTEGER NOT NULL,
    PRIMARY KEY (hour, operation, code, session),
    CHECK (recovered >= 0 AND pending >= 0 AND recovered + pending <= failures)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS tool_misuse_session_operation
    ON tool_misuse_hourly(session, operation, last_failure);
CREATE UNIQUE INDEX IF NOT EXISTS tickets_tool_misuse_bucket
    ON tickets(operation, summary) WHERE ` + toolMisuseTicketScope + `;`

// ToolErrors counts failures and subsequent recoveries attributed to those failures.
type ToolErrors struct {
	Failures  int64 `json:"failures"`
	Recovered int64 `json:"recovered"`
}

// RecordToolMisuse adds one failure and escalates repeated misuse across sessions.
func (s *Store) RecordToolMisuse(ctx context.Context, session, operation, code string) error {
	operation = strings.TrimSpace(operation)
	code = strings.TrimSpace(code)
	if !validToolCall(session, operation) || code == "" || !validText(code, 512) {
		return fmt.Errorf("%w: invalid tool misuse session, operation or code", ErrInvalid)
	}

	now := s.now()
	hour := now.Truncate(time.Hour)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record tool misuse: %w", err)
	}
	defer tx.Rollback()

	// Write first so concurrent stores serialize before reading the current counts.
	if _, err := tx.ExecContext(ctx, `DELETE FROM tool_misuse_hourly WHERE hour < ?`, firstToolErrorHour(hour)); err != nil {
		return fmt.Errorf("prune tool errors: %w", err)
	}
	// A failure after a gap starts a new pending group across all codes and hours.
	if _, err := tx.ExecContext(ctx, `
UPDATE tool_misuse_hourly SET pending = 0
WHERE session = ?1 AND operation = ?2 AND pending > 0 AND (
    SELECT max(last_failure) FROM tool_misuse_hourly WHERE session = ?1 AND operation = ?2
) < ?3`, session, operation, now.Add(-toolRecoveryWindow).UnixMilli()); err != nil {
		return fmt.Errorf("expire pending tool errors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO tool_misuse_hourly (hour, operation, code, session, last_failure, failures, pending)
VALUES (?, ?, ?, ?, ?, 1, 1)
ON CONFLICT (hour, operation, code, session) DO UPDATE SET
    last_failure = max(tool_misuse_hourly.last_failure, excluded.last_failure),
    failures = tool_misuse_hourly.failures + 1,
    pending = tool_misuse_hourly.pending + 1`, hour.UnixMilli(), operation, code, session, now.UnixMilli()); err != nil {
		return fmt.Errorf("count tool misuse: %w", err)
	}

	// The bucket in the summary keeps separate hours distinct. The ticket's unique
	// index also covers resolved tickets, which can only be reopened manually.
	summary := fmt.Sprintf("Repeated tool misuse (%s) during %s UTC", code, hour.UTC().Format("2006-01-02 15:04"))
	if _, err := tx.ExecContext(ctx, `
INSERT INTO tickets (session, profile, storage_group, operation, summary, details, source, count, created_at, updated_at)
SELECT '', '', '', ?2, ?4, '', '`+toolMisuseSource+`', sum(failures), ?5, ?5
FROM tool_misuse_hourly
WHERE hour = ?1 AND operation = ?2 AND code = ?3
HAVING sum(failures) >= 5 AND count(*) >= 2
ON CONFLICT (operation, summary) WHERE `+toolMisuseTicketScope+` DO UPDATE SET
    count = excluded.count,
    updated_at = max(tickets.updated_at, excluded.updated_at)
WHERE tickets.status <> 'resolved'`, hour.UnixMilli(), operation, code, summary, now.UnixMilli()); err != nil {
		return fmt.Errorf("escalate tool misuse: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record tool misuse: %w", err)
	}
	return nil
}

// RecordToolRecovery closes a pending group after a successful call to the same tool.
func (s *Store) RecordToolRecovery(ctx context.Context, session, operation string) error {
	operation = strings.TrimSpace(operation)
	if !validToolCall(session, operation) {
		return fmt.Errorf("%w: invalid tool recovery session or operation", ErrInvalid)
	}

	now := s.now()
	if _, err := s.db.ExecContext(ctx, `
UPDATE tool_misuse_hourly SET recovered = recovered + pending, pending = 0
WHERE session = ?1 AND operation = ?2 AND pending > 0 AND (
    SELECT max(last_failure) FROM tool_misuse_hourly WHERE session = ?1 AND operation = ?2
) BETWEEN ?3 AND ?4`, session, operation, now.Add(-toolRecoveryWindow).UnixMilli(), now.UnixMilli()); err != nil {
		return fmt.Errorf("record tool recovery: %w", err)
	}
	return nil
}

func validToolCall(session, operation string) bool {
	return strings.TrimSpace(session) != "" && validText(session, maxSessionBytes) &&
		operation != "" && validText(operation, 512)
}

func firstToolErrorHour(hour time.Time) int64 {
	return hour.Add(-23 * time.Hour).UnixMilli()
}

func listToolErrors(ctx context.Context, tx *sql.Tx, session string, now time.Time) (ToolErrors, error) {
	hour := now.Truncate(time.Hour)
	query := `SELECT coalesce(sum(failures), 0), coalesce(sum(recovered), 0)
FROM tool_misuse_hourly WHERE hour BETWEEN ? AND ?`
	args := []any{firstToolErrorHour(hour), hour.UnixMilli()}
	if session != "" {
		query += ` AND session = ?`
		args = append(args, session)
	}
	var stats ToolErrors
	err := tx.QueryRowContext(ctx, query, args...).Scan(&stats.Failures, &stats.Recovered)
	return stats, err
}
