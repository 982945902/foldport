package promptstats

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"
)

func TestReplayCompressedByteBudget(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), Filename))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	body := make([]byte, maxReplayBytes)
	random := rand.NewChaCha8([32]byte{1})
	for i := range maxReplayStoredBytes/maxReplayBytes + 1 {
		if _, err := random.Read(body); err != nil {
			t.Fatal(err)
		}
		snap := Snapshot{At: time.Unix(int64(i), 0), Capture: &Capture{ID: fmt.Sprint(i)}, SentContext: body}
		if err := store.Record(ctx, "test", "session", snap, nil); err != nil {
			t.Fatal(err)
		}
	}
	var stored int
	if err := store.db.QueryRow(`SELECT coalesce(sum(length(body)),0) FROM prompt_replay_bodies`).Scan(&stored); err != nil || stored > maxReplayStoredBytes || stored < maxReplayStoredBytes-maxReplayBytes-(1<<20) {
		t.Fatalf("retained %d compressed bytes: %v", stored, err)
	}
	if _, err := ReadReplay(ctx, store.db, "test", "session", "0"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("oldest replay survived compressed-byte eviction: %v", err)
	}
}

func TestReplayRetentionAndIsolation(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), Filename))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	want := []byte(" {\"input\":[\"你好\"]}\n")
	at := time.Now()
	record := func(group, session, id string, body []byte) {
		t.Helper()
		at = at.Add(time.Second)
		if err := store.Record(ctx, group, session, Snapshot{At: at, Capture: &Capture{ID: id}, SentContext: body}, nil); err != nil {
			t.Fatal(err)
		}
	}
	missing := func(group, session, id string) {
		t.Helper()
		if _, err := ReadReplay(ctx, store.db, group, session, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read %s/%s/%s: %v, want missing", group, session, id, err)
		}
	}
	large := bytes.Repeat([]byte("context!"), maxReplayBytes/len("context!"))
	record("test", "large-session", "large", large)
	decoded, err := ReadReplay(ctx, store.db, "test", "large-session", "large")
	if err != nil || !bytes.Equal(decoded, large) {
		t.Fatalf("large replay decoded %d bytes: %v", len(decoded), err)
	}
	var stored int
	if err := store.db.QueryRow(`SELECT length(body) FROM prompt_replay_bodies WHERE session='large-session'`).Scan(&stored); err != nil || stored >= len(large)/2 {
		t.Fatalf("large replay stored %d bytes: %v", stored, err)
	}
	record("test", "session", "disabled", nil)
	record("test", "session", "oversize", make([]byte, maxReplayBytes+1))
	missing("test", "session", "disabled")
	missing("test", "session", "oversize")
	record("test", "session", "old", []byte(`{"input":"old"}`))
	for i := range replayPerSession {
		record("test", "session", fmt.Sprintf("request-%d", i), want)
	}
	missing("test", "session", "old")
	missing("other", "session", "request-0")
	missing("test", "other", "request-0")
	got, err := ReadReplay(ctx, store.db, "test", "session", "request-0")
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("exact replay = %q, %v", got, err)
	}
	record("other", "session", "request-0", want)
	record("test", "other", "request-0", want)
	var bodies int
	if err := store.db.QueryRow(`SELECT count(*) FROM prompt_replay_bodies`).Scan(&bodies); err != nil || bodies != 4 {
		t.Fatalf("scoped replay bodies = %d, %v", bodies, err)
	}
	for i := range replayTotal {
		record("test", fmt.Sprintf("session-%d", i), "request-0", want)
	}
	missing("test", "session", "request-0")
	if err := store.db.QueryRow(`SELECT count(*) FROM prompt_replay_bodies`).Scan(&bodies); err != nil || bodies != replayTotal {
		t.Fatalf("globally retained bodies = %d, %v", bodies, err)
	}
}
