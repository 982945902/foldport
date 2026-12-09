package tickets

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestToolMisuseEscalationSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 2, 12, 5, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "tickets.sqlite")
	clock := func() time.Time { return now }
	store := openToolMisuseStore(t, path, clock)
	for range 5 {
		recordMisuse(t, ctx, store, "session-a", "retrieve", "invalid_input")
	}
	recordMisuse(t, ctx, store, "session-b", "retrieve", "unknown_ref")
	page := listMisuse(t, ctx, store, Filter{})
	if len(page.Tickets) != 0 || page.ToolErrors != (ToolErrors{Failures: 6}) {
		t.Fatalf("one affected session per code should not escalate: %+v", page)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openToolMisuseStore(t, path, clock)
	if err := store.RecordToolRecovery(ctx, "session-a", "retrieve"); err != nil {
		t.Fatal(err)
	}
	recordMisuse(t, ctx, store, "session-b", "retrieve", "invalid_input")
	page = listMisuse(t, ctx, store, Filter{})
	if len(page.Tickets) != 1 || page.ToolErrors != (ToolErrors{Failures: 7, Recovered: 5}) {
		t.Fatalf("escalation and recovery after reopen: %+v", page)
	}
	incident := page.Tickets[0]
	if incident.Kind != IncidentKind || incident.Operation != "retrieve" || incident.Count != 6 || incident.Session != "" {
		t.Fatalf("aggregate incident: %+v", incident)
	}
	if _, err := store.Update(ctx, incident.ID, ResolvedStatus, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openToolMisuseStore(t, path, clock)
	recordMisuse(t, ctx, store, "session-b", "retrieve", "invalid_input")
	page = listMisuse(t, ctx, store, Filter{})
	if len(page.Tickets) != 1 || page.Tickets[0].ID != incident.ID || page.Tickets[0].Status != ResolvedStatus {
		t.Fatalf("failure in a resolved incident's hour created another alert: %+v", page)
	}

	now = now.Add(time.Hour)
	for range 2 {
		recordMisuse(t, ctx, store, "session-a", "retrieve", "invalid_input")
		recordMisuse(t, ctx, store, "session-b", "retrieve", "invalid_input")
	}
	page = listMisuse(t, ctx, store, Filter{})
	if len(page.Tickets) != 1 {
		t.Fatalf("failures from a previous hour affected the alert threshold: %+v", page)
	}
	recordMisuse(t, ctx, store, "session-a", "retrieve", "invalid_input")
	page = listMisuse(t, ctx, store, Filter{})
	if len(page.Tickets) != 2 || page.Tickets[0].Count != 5 || page.Tickets[0].Status != OpenStatus ||
		page.Tickets[1].ID != incident.ID || page.ToolErrors != (ToolErrors{Failures: 13, Recovered: 5}) {
		t.Fatalf("new hour has an independent escalation threshold: %+v", page)
	}
}

func TestToolRecoveryGroupsBySessionAndOperation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 2, 10, 51, 0, 0, time.UTC)
	store := openToolMisuseStore(t, filepath.Join(t.TempDir(), "tickets.sqlite"), func() time.Time { return now })
	recover := func() {
		t.Helper()
		if err := store.RecordToolRecovery(ctx, "session-a", "retrieve"); err != nil {
			t.Fatal(err)
		}
	}
	if page := listMisuse(t, ctx, store, Filter{}); page.ToolErrors != (ToolErrors{}) {
		t.Fatalf("empty store: %+v", page)
	}

	recordMisuse(t, ctx, store, "session-a", "retrieve", "invalid_input")
	recordMisuse(t, ctx, store, "session-a", "retrieve", "invalid_input")
	recordMisuse(t, ctx, store, "session-a", "search", "invalid_input")
	recordMisuse(t, ctx, store, "session-b", "retrieve", "invalid_input")
	now = now.Add(9 * time.Minute)
	recordMisuse(t, ctx, store, "session-a", "retrieve", "unknown_ref")
	now = now.Add(10 * time.Minute)
	recover()
	recover()
	if page := listMisuse(t, ctx, store, Filter{}); page.ToolErrors != (ToolErrors{Failures: 5, Recovered: 3}) {
		t.Fatalf("timely success should recover the full pending group once: %+v", page)
	}
	if page := listMisuse(t, ctx, store, Filter{Session: "session-b"}); page.ToolErrors != (ToolErrors{Failures: 1}) {
		t.Fatalf("unrelated session was recovered: %+v", page)
	}

	recordMisuse(t, ctx, store, "session-a", "retrieve", "invalid_input")
	now = now.Add(10*time.Minute + time.Millisecond)
	recover()
	if page := listMisuse(t, ctx, store, Filter{Session: "session-a"}); page.ToolErrors != (ToolErrors{Failures: 5, Recovered: 3}) {
		t.Fatalf("late success should leave failures unrecovered: %+v", page)
	}
	recordMisuse(t, ctx, store, "session-a", "retrieve", "unknown_ref")
	recover()
	if page := listMisuse(t, ctx, store, Filter{Session: "session-a"}); page.ToolErrors != (ToolErrors{Failures: 6, Recovered: 4}) {
		t.Fatalf("the next success should recover only the new group: %+v", page)
	}

	now = now.Add(23 * time.Hour)
	if page := listMisuse(t, ctx, store, Filter{}); page.ToolErrors != (ToolErrors{Failures: 3, Recovered: 2}) {
		t.Fatalf("24-bucket window should exclude older failure and recovery totals: %+v", page)
	}
	now = now.Add(time.Hour)
	recordMisuse(t, ctx, store, "session-b", "retrieve", "invalid_input")
	if page := listMisuse(t, ctx, store, Filter{}); page.ToolErrors != (ToolErrors{Failures: 1}) {
		t.Fatalf("new failure should be the only remaining failure: %+v", page)
	}
}

func TestConcurrentToolMisuseAcrossStores(t *testing.T) {
	ctx := context.Background()
	clock := func() time.Time { return time.Date(2026, 1, 2, 12, 5, 0, 0, time.UTC) }
	path := filepath.Join(t.TempDir(), "tickets.sqlite")
	stores := []*Store{openToolMisuseStore(t, path, clock), openToolMisuseStore(t, path, clock)}
	sessions := []string{"session-a", "session-b"}
	const calls = 10
	var workers sync.WaitGroup
	for i := range calls {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := stores[i%2].RecordToolMisuse(ctx, sessions[i%2], "retrieve", "invalid_input"); err != nil {
				t.Errorf("record concurrent failure: %v", err)
			}
		}()
	}
	workers.Wait()
	for i := range calls {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := stores[i%2].RecordToolRecovery(ctx, sessions[(i/2)%2], "retrieve"); err != nil {
				t.Errorf("record concurrent recovery: %v", err)
			}
		}()
	}
	workers.Wait()
	page := listMisuse(t, ctx, stores[0], Filter{})
	if len(page.Tickets) != 1 || page.Tickets[0].Count != calls || page.ToolErrors != (ToolErrors{Failures: calls, Recovered: calls}) {
		t.Fatalf("concurrent calls should preserve one incident and count each failure and recovery once: %+v", page)
	}
}

func openToolMisuseStore(t *testing.T, path string, clock func() time.Time) *Store {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	store.now = clock
	t.Cleanup(func() { store.Close() })
	return store
}

func recordMisuse(t *testing.T, ctx context.Context, store *Store, session, operation, code string) {
	t.Helper()
	if err := store.RecordToolMisuse(ctx, session, operation, code); err != nil {
		t.Fatal(err)
	}
}

func listMisuse(t *testing.T, ctx context.Context, store *Store, filter Filter) Page {
	t.Helper()
	page, err := store.List(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	return page
}
