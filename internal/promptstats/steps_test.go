package promptstats

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func TestRecordWaitsForWriterWithoutReplacingNewerSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), Filename)
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	lock, err := other.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	latest := Snapshot{At: time.Unix(2, 0), Model: "latest", SavedTokens: 5, Capture: &Capture{ID: "latest"}}
	if err := recordPrompt(ctx, lock, "group", "session", latest, nil); err != nil {
		t.Fatal(err)
	}

	expired := Snapshot{At: time.Unix(3, 0), Model: "expired", SavedTokens: 50, Capture: &Capture{ID: "expired"}}
	short, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	err = store.Record(short, "group", "session", expired, nil)
	stop()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("record under a held lock = %v, want deadline exceeded", err)
	}

	older := Snapshot{At: time.Unix(1, 0), Model: "older", SavedTokens: 3, Capture: &Capture{ID: "older"}}
	result := make(chan error, 1)
	go func() {
		deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		result <- store.Record(deadline, "group", "session", older, nil)
	}()
	select {
	case err := <-result:
		t.Fatalf("record returned before writer released the lock: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if err := lock.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	var requests, saved, first, last int64
	var model string
	if err := store.db.QueryRow(`SELECT requests,total_saved_tokens,first_at,latest_at,json_extract(CAST(snapshot AS TEXT),'$.model')
		FROM prompt_metrics WHERE storage_group='group' AND session='session'`).Scan(&requests, &saved, &first, &last, &model); err != nil {
		t.Fatal(err)
	}
	if requests != 2 || saved != 8 || first != older.At.UnixNano() || last != latest.At.UnixNano() || model != latest.Model {
		t.Fatalf("unexpected metrics: requests=%d saved=%d first=%d latest=%d model=%q", requests, saved, first, last, model)
	}
	line, err := ReadTimeline(ctx, store.db, "group", "session")
	if err != nil || len(line.Steps) != 2 || line.Steps[0].ID != "older" || line.Steps[1].ID != "latest" {
		t.Fatalf("unexpected timeline: %+v, %v", line, err)
	}
}

func TestRecordCommitLockRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), Filename)
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// A rollback-journal reader permits BEGIN IMMEDIATE and the writes, but
	// blocks COMMIT. Exercise the driver's commit busy timeout directly.
	if _, err := store.db.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	reader, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var requests int64
	if err := reader.QueryRow(`SELECT count(*) FROM prompt_metrics`).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	snap := Snapshot{At: time.Unix(1, 0), Capture: &Capture{ID: "sample"}}
	writeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var sqliteErr sqlite3.Error
	if err := store.Record(writeCtx, "group", "session", snap, nil); !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrBusy {
		t.Fatalf("commit with active reader = %v, want SQLite busy", err)
	}
	if err := reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := store.Record(ctx, "group", "session", snap, nil); err != nil {
		t.Fatal(err)
	}
	line, err := ReadTimeline(ctx, store.db, "group", "session")
	if err != nil || line.Requests != 1 || len(line.Steps) != 1 || line.Steps[0].ID != "sample" {
		t.Fatalf("unexpected timeline after failed commit: %+v, %v", line, err)
	}
}

func TestTimelineCalibration(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), Filename))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 7; i >= 0; i-- {
		actual := []int64{120, 115, 390, 90, 0, 80, 80, 80}[i]
		snap := Snapshot{Model: "m", SentTokens: 100, At: time.Unix(int64(i), 0), Capture: &Capture{ID: strconv.Itoa(i)}}
		if actual > 0 {
			snap.ProviderInputTokens = &actual
		}
		if i == 5 {
			snap.Capture.Signals.Boundary = "compact"
		}
		if i >= 6 {
			snap.Model = "other"
		}
		if err := s.Record(ctx, "work", "s", snap, nil); err != nil {
			t.Fatal(err)
		}
	}
	line, err := ReadTimeline(ctx, s.db, "work", "s")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{0, 0, 0, 120, 118, 0, 0, 0} {
		if got := line.Steps[i]; got.CalibratedTokens != want || got.SentTokens != 100 {
			t.Fatalf("step %d: %+v", i, got)
		}
	}
}

func TestTimelineRetention(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), Filename))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	zero := int64(0)
	for i := 260; i >= 1; i-- {
		c := &Capture{ID: strconv.Itoa(i), Detail: Detail{Items: []Item{{Label: "row" + strconv.Itoa(i)}}}}
		if i >= 259 {
			c.Signals = Signals{Boundary: "b", Change: "reset", Retrieval: "r", Replacement: "f"}
		}
		s := Snapshot{Capture: c, At: time.Unix(int64(i), 0), SavedTokens: 12, ProviderCachedTokens: &zero}
		if err := store.Record(ctx, "work", "a", s, nil); err != nil {
			t.Fatal(err)
		}
	}
	line, err := ReadTimeline(ctx, store.db, "work", "a")
	if err != nil || line.Requests != 260 || len(line.Steps) != 256 || line.Steps[0].ID != "5" || line.Steps[223].Detail || !line.Steps[224].Detail {
		t.Fatal(err, line.Requests, len(line.Steps))
	}
	if strings.Join(line.Steps[254].Events, ",") != "reset,retrieve,compress" || len(line.Steps[255].Events) != 0 || line.Steps[255].ProviderCachedTokens == nil || *line.Steps[255].ProviderCachedTokens != 0 {
		t.Fatal(line.Steps[254:])
	}
	for _, lookup := range [][3]string{{"work", "a", "228"}, {"work", "b", "260"}, {"other", "a", "260"}} {
		if _, err := ReadDetail(ctx, store.db, lookup[0], lookup[1], lookup[2]); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(lookup, err)
		}
	}
	if detail, err := ReadDetail(ctx, store.db, "work", "a", "229"); err != nil || len(detail.Items) != 1 || detail.Items[0].Label != "row229" {
		t.Fatal(detail, err)
	}
}
