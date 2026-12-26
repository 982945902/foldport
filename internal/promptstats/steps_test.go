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
)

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
