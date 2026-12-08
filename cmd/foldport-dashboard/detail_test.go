package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foldport/internal/promptstats"
)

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
