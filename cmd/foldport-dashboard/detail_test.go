package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foldport/internal/archive"
	"foldport/internal/promptstats"
)

func TestReplayBackupCleanup(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	const group, id = "test", "replay-session"
	archivePath := filepath.Join(state, "groups", group, "archive.sqlite")
	archiveStore, err := archive.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := archiveStore.Close(); err != nil {
		t.Fatal(err)
	}
	metrics, err := promptstats.Open(filepath.Join(state, promptstats.Filename))
	if err != nil {
		t.Fatal(err)
	}
	const exact = " {\"input\":\"<tag>你好\"}\n"
	for _, session := range []string{id, "neighbor"} {
		if err := metrics.Record(ctx, group, session, promptstats.Snapshot{
			At: time.Now(), Capture: &promptstats.Capture{ID: "request"}, SentContext: []byte(exact),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := metrics.Close(); err != nil {
		t.Fatal(err)
	}
	d := &dashboard{state: state, cached: overview{Sessions: []*session{
		{Key: sessionKey(id), Group: group, ID: id},
		{Key: sessionKey("neighbor"), Group: group, ID: "neighbor"},
	}}}
	read := func(id string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("key", sessionKey(id))
		req.SetPathValue("id", "request")
		res := httptest.NewRecorder()
		d.serveReplay(res, req)
		if res.Code != status || status == http.StatusOK && (res.Body.String() != exact || res.Header().Get("Content-Type") != "application/octet-stream") {
			t.Fatalf("replay %s: status %d, body %q, headers %v", id, res.Code, res.Body.String(), res.Header())
		}
	}
	read(id, http.StatusOK)
	backup := filepath.Join(state, "backup.sqlite")
	if err := os.WriteFile(backup, nil, 0600); err != nil {
		t.Fatal(err)
	}
	selection := archive.SessionBackup{Group: group, Session: id, Profile: "test"}
	if err := archive.ExportSession(ctx, state, backup, selection); err != nil {
		t.Fatal(err)
	}
	if got, err := archive.InspectSessionBackup(ctx, backup); err != nil || got != selection {
		t.Fatalf("inspect replay backup = %+v, %v", got, err)
	}
	if err := archive.DeleteSession(ctx, state, selection); err != nil {
		t.Fatal(err)
	}
	read(id, http.StatusNotFound)
	read("neighbor", http.StatusOK)
	db, err := d.openPromptMetrics()
	if err != nil {
		t.Fatal(err)
	}
	var bodies int
	err = db.QueryRow(`SELECT count(*) FROM prompt_replay_bodies WHERE storage_group=? AND session=?`, group, id).Scan(&bodies)
	db.Close()
	if err != nil || bodies != 0 {
		t.Fatalf("deleted session retained %d bodies: %v", bodies, err)
	}
	if err := archive.ImportSession(ctx, state, backup, selection); err != nil {
		t.Fatal(err)
	}
	read(id, http.StatusOK)
}

func TestFoldPreview(t *testing.T) {
	if got := foldPreview("  \n\t  "); got != "" {
		t.Fatalf("blank preview = %q, want empty", got)
	}
	if got := foldPreview("CANN 9.2.1\n  verified on .101"); got != "CANN 9.2.1 verified on .101" {
		t.Fatalf("collapsed preview = %q", got)
	}
	long := strings.Repeat("验证通过的摘要内容", 10)
	got := foldPreview(long)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("expected truncated preview with ellipsis, got %q", got)
	}
	if len([]rune(got)) > 49 {
		t.Fatalf("preview too long (%d runes): %q", len([]rune(got)), got)
	}
}

func TestPromptContextWithSideRequests(t *testing.T) {
	const id, group = "test-session", "ops"
	current := &session{Key: sessionKey(id), ID: id, Group: group}
	d := &dashboard{state: t.TempDir(), cached: overview{Sessions: []*session{current}}}
	store, err := promptstats.Open(filepath.Join(d.state, promptstats.Filename))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	input, cached := int64(1500), int64(1200)
	if err := store.RecordSide(ctx, id, "recap", at, &input, &cached); err != nil {
		t.Fatal(err)
	}
	wantSide := promptstats.SideMetric{
		Purpose: "recap", Requests: 1, MeasuredRequests: 1,
		InputTokens: input, CachedTokens: cached, LatestAt: at,
	}
	read := func() *promptContext {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+current.Key+"/context", nil)
		req.SetPathValue("key", current.Key)
		res := httptest.NewRecorder()
		d.servePromptContext(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("context response status = %d, body = %s", res.Code, res.Body.String())
		}
		var got *promptContext
		if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got == nil || len(got.SideRequests) != 1 || got.SideRequests[0] != wantSide {
			t.Fatalf("side request missing or incorrect in %s", res.Body.String())
		}
		return got
	}
	if got := read(); !got.At.IsZero() || got.Requests != 0 {
		t.Fatalf("side-only context returned a main request: %+v", got)
	}
	if err := store.Record(ctx, group, id, promptstats.Snapshot{At: at, RequestKind: "main", SavedTokens: 200}, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(); !got.At.Equal(at) || got.RequestKind != "main" || got.Requests != 1 || got.TotalSavedTokens != 200 {
		t.Fatalf("main context was lost when merging side requests: %+v", got)
	}
}
