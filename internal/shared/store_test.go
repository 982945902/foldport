package shared

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestExpiredMount(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	r, err := s.Publish(ctx, "space", "owner", "topic", "summary", []string{"reader"}, Span{Start: "x", End: "x", Entries: []Entry{{ID: "x", Role: "user", Text: "data"}}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.Mount(ctx, "space", "reader", r.ID, 900)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE mounts SET expires=0 WHERE id=?`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read(ctx, "space", "reader", m.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatal("expired handle still readable", err)
	}
	list, err := s.List(ctx, "space", "reader", "", "", 1)
	if err != nil || len(list) != 1 || !list[0].Authorized || list[0].Mount != "" || list[0].Expires != 0 {
		t.Fatal(list, err)
	}
	renewed, err := s.Mount(ctx, "space", "reader", r.ID, 900)
	if err != nil || renewed.ID == m.ID {
		t.Fatal(renewed, err)
	}
	if _, _, err := s.Read(ctx, "space", "reader", m.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatal("renewal revived old handle", err)
	}
}
