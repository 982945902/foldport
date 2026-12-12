package archive

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	_, offers, err := store.SyncFoldOfferIDs(ctx, "current", 0, units, true, 1, 0, nil, FoldOfferTrace{})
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
	_, otherOffers, err := store.SyncFoldOfferIDs(ctx, "other", 0, units, true, 1, 0, nil, FoldOfferTrace{})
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

	views, next, err := store.SyncFoldOfferIDs(ctx, "current", 0, units, false, 1, 0, nil, FoldOfferTrace{})
	if err != nil || len(next) != 0 || len(views) != 1 || views[0].Ref != ref {
		t.Fatalf("sync after commit = %+v, %+v, %v", views, next, err)
	}
	if repeat, err := store.CommitHistoryOffer(ctx, "current", 0, offers[0].ID, submission); err != nil || repeat != ref {
		t.Fatalf("retry after no-offer projection = %q, %v", repeat, err)
	}
	if _, err := store.db.Exec(`UPDATE history_fold_grants SET expires=? WHERE session=? AND id=?`, time.Now().Add(-time.Second).UnixMicro(), "current", offers[1].ID); err != nil {
		t.Fatal(err)
	}
	var expired *FoldOfferRejection
	if _, err := store.CommitHistoryOffer(ctx, "current", 0, offers[1].ID, submission); !errors.As(err, &expired) || expired.Reason != "expired" {
		t.Fatalf("expired offer returned %v", err)
	}

	if _, _, err := store.SyncFoldOffers(ctx, "other", 0, units, true, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitHistoryOffer(ctx, "other", 0, otherOffers[0].ID, submission); err != nil {
		t.Fatalf("legacy projection revoked a structured grant: %v", err)
	}
	if _, err := store.CommitHistoryFolds(ctx, "other", 0, []FoldSubmission{submission}); err != nil {
		t.Fatalf("legacy commit: %v", err)
	}
}

func TestExpiredFoldOfferRequiresMatchingCurrentHistory(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const anchor = "m00002_original"
	const original = `"an original result from this history"`
	unit := FoldOffer{First: 2, Past: 3, StartRef: anchor, EndRef: anchor, Body: []byte(original), Separator: []byte(",")}
	submit := FoldSubmission{Topic: "Result", Summary: "Verified", MessageBytes: 8}
	for _, tc := range []struct {
		name, actual, rejection string
		age                     time.Duration
		sourceExpired           bool
	}{
		{name: "same history", actual: anchor, age: 90 * time.Minute},
		{name: "changed branch", actual: "m00002_changed", age: 90 * time.Minute, rejection: "branch_changed"},
		{name: "source expired", actual: anchor, age: 90 * time.Minute, sourceExpired: true, rejection: "expired"},
		{name: "outside recovery window", actual: anchor, age: 25 * time.Hour, rejection: "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, offers, err := store.SyncFoldOfferIDs(ctx, tc.name, 0, []FoldOffer{unit}, true, 0, 0, nil, FoldOfferTrace{})
			if err != nil || len(offers) != 1 {
				t.Fatalf("issue: %v, %v", offers, err)
			}
			id := offers[0].ID
			past := time.Now().Add(-tc.age).UnixMicro()
			var sourceExpiry any
			if tc.sourceExpired {
				sourceExpiry = past
			}
			if _, err := store.db.Exec(`UPDATE history_fold_grants SET expires=?,source_expiry=? WHERE session=? AND id=?`, past, sourceExpiry, tc.name, id); err != nil {
				t.Fatal(err)
			}
			if ref, err := store.CommitHistoryOffer(ctx, tc.name, 0, id, submit); ref != "" || !errors.Is(err, ErrStaleOffer) {
				t.Fatalf("submission without proof = %q, %v", ref, err)
			}
			if err := store.CheckFoldOfferBranch(ctx, tc.name, func(position int) (string, error) {
				if position != 2 {
					t.Fatalf("proof used wire position %d rather than history position 2", position)
				}
				return tc.actual, nil
			}); err != nil {
				t.Fatal(err)
			}
			ref, err := store.CommitHistoryOffer(ctx, tc.name, 0, id, submit)
			if tc.rejection != "" {
				var rejected *FoldOfferRejection
				if tc.name == "outside recovery window" && errors.As(err, &rejected) && rejected.Reason == "unknown_offer" {
					return // The background reaper may have removed the expired grant.
				}
				if ref != "" || !errors.As(err, &rejected) || rejected.Reason != tc.rejection {
					t.Fatalf("submission after proof = %q, %#v", ref, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if entry, err := store.Get(ctx, tc.name, ref); err != nil || entry.Text != "["+original+"]" {
				t.Fatalf("recovered original = %+v, %v", entry, err)
			}
		})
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
	_, offers, err := store.SyncFoldOfferIDs(ctx, "session", 0, units, true, 1, 0, nil, FoldOfferTrace{})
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

func TestStructuredFoldOffersAcrossBatches(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "archive.sqlite")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const session = "multiple-batches"
	unit := FoldOffer{First: 1, Past: 2, StartRef: "item-1", EndRef: "item-1", Body: []byte(`"original item one"`), Separator: []byte(",")}
	more := FoldOffer{First: 2, Past: 3, StartRef: "item-2", EndRef: "item-2", Body: []byte(`"original item two"`), Separator: []byte(",")}
	_, older, err := store.SyncFoldOfferIDs(ctx, session, 0, []FoldOffer{unit}, true, 0, 0, nil, FoldOfferTrace{RequestID: "first"})
	if err != nil || len(older) != 1 {
		t.Fatalf("first offer: %v, %v", older, err)
	}
	_, newer, err := store.SyncFoldOfferIDs(ctx, session, 0, []FoldOffer{unit, more}, true, 0, 0, nil, FoldOfferTrace{RequestID: "second"})
	if err != nil || len(newer) != 1 || older[0].ID == newer[0].ID {
		t.Fatalf("second offer: %v, %v", newer, err)
	}
	summary := FoldSubmission{Summary: "summary", MessageBytes: 8}
	if ref, err := store.CommitHistoryOffer(ctx, session, 0, older[0].ID, summary); err != nil || ref == "" {
		t.Fatalf("first batch after newer issue = %q, %v", ref, err)
	}
	var covered *FoldOfferRejection
	if _, err := store.CommitHistoryOffer(ctx, session, 0, newer[0].ID, summary); !errors.As(err, &covered) || covered.Reason != "covered" || covered.BatchID != "second" {
		t.Fatalf("overlapping offer after commit = %#v", err)
	}
}

func TestStructuredFoldOfferUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.sqlite")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const id = "o_AAAAAAAAAAA"
	_, err = store.db.Exec(`CREATE TABLE history_offer_ids (session TEXT, id TEXT, first INTEGER, past INTEGER, start_ref TEXT, end_ref TEXT);
	    INSERT INTO history_offers VALUES ('upgraded',1,2,'start','start',x'2c',x'226f726967696e616c206f6e6522',NULL),
	    ('upgraded',2,3,'end','end',x'2c20',x'226f726967696e616c2074776f22',NULL);
	    INSERT INTO history_offer_ids VALUES ('upgraded',?,1,3,'start','end');`, id)
	closeErr := store.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("prepare old database: %v, %v", err, closeErr)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	ref, err := store.CommitHistoryOffer(ctx, "upgraded", 0, id, FoldSubmission{Summary: "summary", MessageBytes: 8})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, "upgraded", ref)
	if err != nil || entry.Text != `["original one", "original two"]` {
		t.Fatalf("migrated original: %q, %v", entry.Text, err)
	}
}

func TestGeneratedFoldRacePreservesManualPlacements(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	units := []FoldOffer{
		{First: 1, Past: 2, StartRef: "a", EndRef: "a", Body: []byte(`"first original"`), Separator: []byte(",")},
		{First: 3, Past: 4, StartRef: "b", EndRef: "b", Body: []byte(`"second original"`), Separator: []byte(",")},
	}
	_, grants, err := s.SyncFoldOfferIDs(ctx, "owner", 0, units, true, 0, 1, nil, FoldOfferTrace{})
	if err != nil || len(grants) != 2 {
		t.Fatalf("issue: %v", err)
	}
	var batch []GeneratedFold
	for _, u := range units {
		batch = append(batch, GeneratedFold{FoldSubmission: FoldSubmission{StartRef: u.StartRef, EndRef: u.EndRef, Summary: "worker", MessageBytes: 6}, First: u.First, Past: u.Past, Source: u.Body})
	}
	ref, err := s.CommitHistoryOffer(ctx, "owner", 0, grants[1].ID, FoldSubmission{Summary: "manual", MessageBytes: 6})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitGeneratedFolds(ctx, "owner", 0, units, batch); !errors.Is(err, errStaleFold) {
		t.Fatalf("overlap was not rejected: %v", err)
	}
	views, err := s.MatchHistoryFolds(ctx, "owner", units)
	if err != nil || len(views) != 1 || views[0].Ref != ref || views[0].Summary != "manual" {
		t.Fatalf("manual winner or rollback lost: %+v, %v", views, err)
	}
	if _, err := s.CommitHistoryOffer(ctx, "owner", 0, grants[0].ID, FoldSubmission{Summary: "later", MessageBytes: 5}); err != nil {
		t.Fatalf("rollback lost an independent grant: %v", err)
	}
}
