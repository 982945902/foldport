package tickets

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestStoreDeduplicatesPendingReportsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tickets.sqlite")
	open := func() *Store {
		t.Helper()
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		return store
	}
	store := open()
	ctx := context.Background()
	input := Report{
		Session: "session-a", Profile: "work", Group: "default", Operation: "sample",
		Summary: "operation failed", Details: "first failure", Source: "automatic",
	}
	first, err := store.Report(ctx, input)
	if err != nil || first.ID <= 0 || first.Status != OpenStatus || first.Count != 1 || first.CreatedAt.IsZero() {
		t.Fatalf("report: %+v, %v", first, err)
	}
	input.Details = "updated failure details"
	note := "investigating"
	progress, err := store.Update(ctx, first.ID, InProgressStatus, &note)
	if err != nil || progress.Status != InProgressStatus || progress.Note != note {
		t.Fatalf("start progress: %+v, %v", progress, err)
	}
	second, err := store.Report(ctx, input)
	if err != nil || second.ID != first.ID || second.Count != 2 || second.Details != input.Details || second.Note != note {
		t.Fatalf("deduplicated report: %+v, %v", second, err)
	}

	const concurrentReports = 8
	input.Details = " \t"
	other := open()
	var active sync.WaitGroup
	for n := range concurrentReports {
		writer := store
		if n%2 == 0 {
			writer = other
		}
		active.Add(1)
		go func() {
			defer active.Done()
			got, err := writer.Report(ctx, input)
			if err != nil || got.ID != first.ID || got.Status != InProgressStatus {
				t.Errorf("concurrent report: %+v, %v", got, err)
			}
		}()
	}
	active.Wait()
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	page, err := store.List(ctx, Filter{Status: InProgressStatus, Session: input.Session})
	if err != nil || len(page.Tickets) != 1 {
		t.Fatalf("list after reopen: %+v, %v", page, err)
	}
	persisted := page.Tickets[0]
	if persisted.ID != first.ID || persisted.Count != 2+concurrentReports || persisted.Details != second.Details ||
		persisted.Note != note || persisted.CreatedAt != first.CreatedAt || persisted.UpdatedAt.Before(persisted.CreatedAt) {
		t.Fatalf("persisted ticket: %+v", persisted)
	}
	loaded, err := store.Get(ctx, first.ID)
	if err != nil || loaded != persisted {
		t.Fatalf("get persisted ticket: %+v, %v", loaded, err)
	}
	if _, err := store.Get(ctx, first.ID+1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing ticket: %v", err)
	}
	resolved, err := store.Update(ctx, first.ID, ResolvedStatus, nil)
	if err != nil || resolved.Status != ResolvedStatus || resolved.Note != note {
		t.Fatalf("resolve: %+v, %v", resolved, err)
	}
	next, err := store.Report(ctx, input)
	if err != nil || next.ID <= first.ID || next.Status != OpenStatus || next.Count != 1 {
		t.Fatalf("report after resolution: %+v, %v", next, err)
	}
	if _, err := store.Update(ctx, first.ID, OpenStatus, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("reopen with active duplicate: %v", err)
	}
	empty := ""
	cleared, err := store.Update(ctx, first.ID, ResolvedStatus, &empty)
	if err != nil || cleared.Note != "" {
		t.Fatalf("clear note: %+v, %v", cleared, err)
	}
	older, err := store.List(ctx, Filter{Before: next.ID})
	if err != nil || len(older.Tickets) != 1 || older.Tickets[0].ID != first.ID {
		t.Fatalf("list before newer ticket: %+v, %v", older, err)
	}
}
