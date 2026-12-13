package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOMPRunScope(t *testing.T) {
	const header = "X-Foldport-Omp-Run-Id"
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
		want   string
	}{
		{"main with separate provider route", func(r *http.Request) { r.Header.Set("Session_id", "shared-route") }, "run-1"},
		{"missing run", func(r *http.Request) { r.Header.Del(header) }, ""},
		{"conflicting runs", func(r *http.Request) { r.Header.Add(header, "run-2") }, ""},
		{"duplicate session", func(r *http.Request) { r.Header.Add("X-Foldport-Session", "other") }, ""},
		{"implicit session", func(r *http.Request) { r.Header.Del("X-Foldport-Session") }, ""},
		{"different session", func(r *http.Request) { r.Header.Set("X-Foldport-Session", "other") }, ""},
		{"conflicting owner", func(r *http.Request) { r.Header.Set("X-Bili-Plugin-Conversation", "other") }, ""},
		{"stateless", func(r *http.Request) { r.Header.Set("X-Foldport-Stateless", "1") }, ""},
		{"side request", func(r *http.Request) { r.Header.Set("X-Foldport-Parent-Session", "parent") }, ""},
		{"missing kind", func(r *http.Request) { r.Header.Del("X-Foldport-Request-Kind") }, ""},
		{"advisor", func(r *http.Request) { r.Header.Set("X-Foldport-Request-Kind", "advisor") }, ""},
		{"multiple kinds", func(r *http.Request) { r.Header.Add("X-Foldport-Request-Kind", "main") }, ""},
		{"unrelated route", func(r *http.Request) { r.URL.Path = "/mcp" }, ""},
		{"nonlocal", func(r *http.Request) { r.RemoteAddr = "192.0.2.1:12345" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", nil)
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set(header, "run-1")
			r.Header.Set("X-Foldport-Session", "owner")
			r.Header.Set("X-Foldport-Request-Kind", "main")
			tc.change(r)
			if got := takeOMPRunID(r, "owner"); got != tc.want {
				t.Fatalf("run = %q, want %q", got, tc.want)
			}
			if len(r.Header.Values(header)) != 0 {
				t.Error("private header remains visible to plugins")
			}
		})
	}
}
