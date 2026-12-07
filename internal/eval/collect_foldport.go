package eval

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const offerNoticeBudgetBytes = 24 << 10

type foldportSnapshotData struct {
	bySession         map[string]*foldportSessionRow
	totalSavedTokens  int64
	firstSavedTokens  int64
	replaySavedTokens int64
	evalTrimmed       int
	evalLegacy        int
	jevTrimmed        int
	jevFullPinned     int
	activeSummaries   int
	pendingFolds      int
	offerNotices      []OfferNoticeStatus
	maxOfferBytes     int
}

type foldportSessionRow struct {
	group         string
	session       string
	savedTokens   int64
	latestAt      time.Time
	latestModel   string
	latestWindow  int
	latestContext int
}

func collectFoldportMetrics(ctx context.Context, stateDir string, since time.Time, out *foldportSnapshotData) (bool, error) {
	path := filepath.Join(stateDir, "prompt-metrics.sqlite")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return false, err
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `SELECT storage_group, session, latest_at, total_saved_tokens, snapshot FROM prompt_metrics`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	activeSessions := make(map[string]struct{})
	for rows.Next() {
		var group, session string
		var latestAtVal any
		var totalSaved int64
		var snapRaw []byte
		if err := rows.Scan(&group, &session, &latestAtVal, &totalSaved, &snapRaw); err != nil {
			continue
		}
		var snap struct {
			At         time.Time `json:"at"`
			Model      string    `json:"model"`
			Window     int       `json:"window"`
			SentTokens int       `json:"sentTokens"`
		}
		_ = json.Unmarshal(snapRaw, &snap)

		latestAt := parsePromptMetricsTime(latestAtVal, snap.At)
		// Strictly exclude sessions whose latest_at is missing or outside the window.
		if latestAt.IsZero() || latestAt.Before(since) {
			continue
		}
		activeSessions[group+"\x00"+session] = struct{}{}
		row := out.ensureSession(session)
		if row.group == "" {
			row.group = group
		}
		row.savedTokens += totalSaved
		if latestAt.After(row.latestAt) {
			row.latestAt = latestAt
			row.latestModel = snap.Model
			row.latestWindow = snap.Window
			row.latestContext = snap.SentTokens
		}
		out.totalSavedTokens += totalSaved
	}

	// Optional savings attribution totals (cumulative totals scoped only to sessions active in this window).
	if sRows, err := db.QueryContext(ctx, `SELECT storage_group, session, first_saved_tokens, replay_saved_tokens FROM prompt_savings`); err == nil {
		for sRows.Next() {
			var group, session string
			var firstSaved, replaySaved int64
			if sRows.Scan(&group, &session, &firstSaved, &replaySaved) != nil {
				continue
			}
			if _, ok := activeSessions[group+"\x00"+session]; !ok {
				continue
			}
			out.firstSavedTokens += firstSaved
			out.replaySavedTokens += replaySaved
		}
		sRows.Close()
	}
	return true, nil
}

// parsePromptMetricsTime handles Foldport's native Unix-nanosecond INTEGER column
// as well as numeric strings or RFC3339 timestamps, falling back to snapshot.at.
func parsePromptMetricsTime(val any, fallback time.Time) time.Time {
	switch v := val.(type) {
	case int64:
		if v > 0 {
			return unixSmart(v)
		}
	case float64:
		if v > 0 {
			return unixSmart(int64(v))
		}
	case []byte:
		if t := parseTimeString(string(v)); !t.IsZero() {
			return t
		}
	case string:
		if t := parseTimeString(v); !t.IsZero() {
			return t
		}
	}
	return fallback
}

func parseTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		return unixSmart(n)
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Time{}
}

func unixSmart(n int64) time.Time {
	switch {
	case n >= 1e17:
		return time.Unix(0, n)
	case n >= 1e14:
		return time.UnixMicro(n)
	case n >= 1e11:
		return time.UnixMilli(n)
	default:
		return time.Unix(n, 0)
	}
}

func collectFoldportArchive(ctx context.Context, stateDir string, out *foldportSnapshotData) (bool, error) {
	paths, err := filepath.Glob(filepath.Join(stateDir, "groups", "*", "archive.sqlite"))
	if err != nil || len(paths) == 0 {
		return false, err
	}
	loadedAny := false
	for _, path := range paths {
		group := filepath.Base(filepath.Dir(path))
		db, err := openReadOnlySQLite(path)
		if err != nil {
			continue
		}
		loadedAny = true

		// Lightweight indexed queries only (avoid scanning archive_entries.body).
		if rows, err := db.QueryContext(ctx, `
			SELECT
				CASE
					WHEN proof LIKE '%.eval2' THEN 'eval2'
					WHEN proof LIKE '%.eval1' THEN 'eval1'
					ELSE 'other'
				END AS ptype,
				CASE WHEN ref = 'FULL' THEN 'FULL' ELSE 'trimmed' END AS mode,
				COUNT(*)
			FROM jev_views
			GROUP BY 1, 2`); err == nil {
			for rows.Next() {
				var ptype, mode string
				var n int
				if rows.Scan(&ptype, &mode, &n) != nil {
					continue
				}
				if mode == "FULL" {
					out.jevFullPinned += n
				} else {
					out.jevTrimmed += n
					if ptype == "eval2" {
						out.evalTrimmed += n
					} else if ptype == "eval1" {
						out.evalLegacy += n
					}
				}
			}
			rows.Close()
		}

		var count int
		if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM history_summaries`).Scan(&count) == nil {
			out.activeSummaries += count
		}
		if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM history_pending_folds`).Scan(&count) == nil {
			out.pendingFolds += count
		}
		if rows, err := db.QueryContext(ctx, `SELECT session, profile, body FROM history_offer_notices`); err == nil {
			for rows.Next() {
				var session, profile string
				var body []byte
				if rows.Scan(&session, &profile, &body) != nil {
					continue
				}
				size := len(body)
				if size > out.maxOfferBytes {
					out.maxOfferBytes = size
				}
				var parsed struct {
					Notices []json.RawMessage `json:"notices"`
				}
				_ = json.Unmarshal(body, &parsed)
				out.offerNotices = append(out.offerNotices, OfferNoticeStatus{
					Group:       group,
					Session:     session,
					Profile:     profile,
					Bytes:       size,
					NoticeCount: len(parsed.Notices),
					BudgetRatio: float64(size) / float64(offerNoticeBudgetBytes),
				})
			}
			rows.Close()
		}
		db.Close()
	}
	slices.SortFunc(out.offerNotices, func(a, b OfferNoticeStatus) int {
		return b.Bytes - a.Bytes
	})
	return loadedAny, nil
}

var (
	reSessionField = regexp.MustCompile(`\bsession=([^\s]+)`)
	reReasonField  = regexp.MustCompile(`\breason=([^\s]+)`)
	reFoldsField   = regexp.MustCompile(`\bfolds=(\d+)`)
	reResultField  = regexp.MustCompile(`\bresult=([^\s]+)`)
)

func collectFoldportLog(logPath string, since, until time.Time, loc *time.Location) (*logEvents, bool, error) {
	if logPath == "" {
		return &logEvents{}, false, nil
	}
	f, err := os.Open(logPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &logEvents{}, false, nil
		}
		return &logEvents{}, false, err
	}
	defer f.Close()

	if loc == nil {
		loc = time.Local
	}
	events := &logEvents{
		offersIssued:     make(map[string][]time.Time),
		submittedApplied: make(map[string][]submittedApplyEvent),
	}
	// Expand window slightly at edges so restarts/offers right before `since` still correlate.
	scanSince := since.Add(-3 * time.Minute)
	scanUntil := until.Add(1 * time.Minute)

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 20 || line[4] != '/' || line[7] != '/' || line[10] != ' ' {
			continue
		}
		ts, err := time.ParseInLocation("2006/01/02 15:04:05", line[:19], loc)
		if err != nil {
			continue
		}
		if ts.Before(scanSince) || ts.After(scanUntil) {
			continue
		}
		switch {
		case strings.Contains(line, "Foldport listening on"):
			events.restarts = append(events.restarts, ts)
		case strings.Contains(line, "history offers issued"):
			if m := reSessionField.FindStringSubmatch(line); len(m) == 2 {
				events.offersIssued[m[1]] = append(events.offersIssued[m[1]], ts)
			}
		case strings.Contains(line, "submitted summary batch applied"):
			mSess := reSessionField.FindStringSubmatch(line)
			if len(mSess) == 2 {
				reason := ""
				if m := reReasonField.FindStringSubmatch(line); len(m) == 2 {
					reason = m[1]
				}
				folds := 0
				if m := reFoldsField.FindStringSubmatch(line); len(m) == 2 {
					folds, _ = strconv.Atoi(m[1])
				}
				events.submittedApplied[mSess[1]] = append(events.submittedApplied[mSess[1]], submittedApplyEvent{
					at: ts, reason: reason, folds: folds,
				})
			}
		case !ts.Before(since) && !ts.After(until) && strings.Contains(line, "operation=tool_output_trim"):
			events.toolTrimAttempts++
			if m := reResultField.FindStringSubmatch(line); len(m) == 2 && m[1] == "inline_fallback" {
				events.toolTrimFallbacks++
			}
		case !ts.Before(since) && !ts.After(until) && strings.Contains(line, "operation=history_summary"):
			events.summaryCalls++
			if m := reResultField.FindStringSubmatch(line); len(m) == 2 && m[1] != "generated" {
				events.summaryFailures++
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return events, true, err
	}
	return events, true, nil
}

func (f *foldportSnapshotData) ensureSession(session string) *foldportSessionRow {
	if f.bySession == nil {
		f.bySession = make(map[string]*foldportSessionRow)
	}
	row := f.bySession[session]
	if row == nil {
		row = &foldportSessionRow{session: session}
		f.bySession[session] = row
	}
	return row
}

func openReadOnlySQLite(path string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
