package archive

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestStructuredFoldOfferGrants(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	units := []FoldOffer{
		{First: 1, Past: 2, StartRef: "item-1", EndRef: "item-1", Body: []byte(`"first item"`), Separator: []byte(","), Weight: 1},
		{First: 2, Past: 3, StartRef: "item-2", EndRef: "item-2", Body: []byte(`"second item"`), Separator: []byte(",\n\t"), Weight: 1},
		{First: 4, Past: 5, StartRef: "item-4", EndRef: "item-4", Body: []byte(`"fourth item"`), Separator: []byte(","), Weight: 1},
	}
	_, offers, err := store.SyncFoldOfferIDs(ctx, "current", 0, units, true, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(offers) != 2 || offers[0].First != 1 || offers[0].Past != 3 || offers[0].StartRef != "item-1" || offers[0].EndRef != "item-2" || offers[1].First != 4 || offers[1].Past != 5 {
		t.Fatalf("unexpected advertised spans: %+v", offers)
	}
	if len(offers[0].ID) != 13 || len(offers[1].ID) != 13 || offers[0].ID == offers[1].ID {
		t.Fatalf("unexpected IDs: %q, %q", offers[0].ID, offers[1].ID)
	}

	submission := FoldSubmission{StartRef: "item-4", EndRef: "item-4", Summary: "summary", MessageBytes: 8}
	_, otherOffers, err := store.SyncFoldOfferIDs(ctx, "other", 0, units, true, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(otherOffers) != 2 {
		t.Fatalf("unexpected spans in other session: %+v", otherOffers)
	}
	if _, err := store.CommitHistoryOffer(ctx, "other", 0, offers[0].ID, submission); !errors.Is(err, ErrStaleOffer) {
		t.Fatalf("foreign ID returned %v", err)
	}
	if _, err := store.CommitHistoryOffer(ctx, "current", 0, "item-1", submission); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("malformed ID returned %v", err)
	}
	ref, err := store.CommitHistoryOffer(ctx, "current", 0, offers[0].ID, submission)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, "current", ref)
	if err != nil || entry.Text != "[\"first item\",\n\t\"second item\"]" {
		t.Fatalf("archived span = %q, err = %v", entry.Text, err)
	}
	if repeat, err := store.CommitHistoryOffer(ctx, "current", 0, offers[0].ID, submission); err != nil || repeat != ref {
		t.Fatalf("repeat = %q, %v (wanted %q)", repeat, err, ref)
	}

	views, next, err := store.SyncFoldOfferIDs(ctx, "current", 0, units, false, 1, 0)
	if err != nil || len(next) != 0 || len(views) != 1 || views[0].Ref != ref {
		t.Fatalf("sync after commit = %+v, %+v, %v", views, next, err)
	}
	for _, offer := range offers {
		if _, err := store.CommitHistoryOffer(ctx, "current", 0, offer.ID, submission); !errors.Is(err, ErrStaleOffer) {
			t.Errorf("unadvertised ID %q returned %v", offer.ID, err)
		}
	}

	if _, _, err := store.SyncFoldOffers(ctx, "other", 0, units, true, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitHistoryOffer(ctx, "other", 0, otherOffers[1].ID, submission); !errors.Is(err, ErrStaleOffer) {
		t.Fatalf("ID after legacy sync returned %v", err)
	}
	if _, err := store.CommitHistoryFolds(ctx, "other", 0, []FoldSubmission{submission}); err != nil {
		t.Fatalf("legacy commit: %v", err)
	}
}

func TestStructuredFoldOfferSize(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	small := []byte(`"` + strings.Repeat("s", (12<<10)-3) + `"`)
	large := []byte(`"` + strings.Repeat("l", 25<<10) + `","second item in the same group"`)
	units := []FoldOffer{
		{First: 1, Past: 2, StartRef: "item-1", EndRef: "item-1", Body: small, Separator: []byte(","), Weight: 1},
		{First: 2, Past: 3, StartRef: "item-2", EndRef: "item-2", Body: small, Separator: []byte(", "), Weight: 1},
		{First: 3, Past: 5, StartRef: "item-3", EndRef: "item-4", Body: large, Separator: []byte(","), Weight: 1},
		{First: 5, Past: 6, StartRef: "item-5", EndRef: "item-5", Body: small, Separator: []byte(","), Weight: 1},
	}
	_, offers, err := store.SyncFoldOfferIDs(ctx, "session", 0, units, true, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(offers) != 3 || offers[0].First != 1 || offers[0].Past != 3 || offers[1].First != 3 || offers[1].Past != 5 || offers[2].First != 5 || offers[2].Past != 6 {
		t.Fatalf("unexpected size-limited spans: %+v", offers)
	}
	if _, err := store.CommitHistoryOffer(ctx, "session", 0, offers[1].ID, FoldSubmission{Summary: "summary", MessageBytes: 8}); err != nil {
		t.Fatalf("oversized indivisible group could not be submitted: %v", err)
	}
}
