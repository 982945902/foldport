package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTicketAdminRoutesRequireLocalRequests(t *testing.T) {
	var server Server
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, ticketsEndpoint},
		{http.MethodPost, ticketsEndpoint},
		{http.MethodGet, ticketsEndpoint + "/1"},
		{http.MethodPatch, ticketsEndpoint + "/1"},
	} {
		for _, test := range []struct {
			name, remote, host, origin string
			status                     int
		}{
			{"remote address", "192.0.2.1:12345", "localhost", "", http.StatusForbidden},
			{"nonlocal host", "127.0.0.1:12345", "example.test", "", http.StatusForbidden},
			{"cross-origin request", "127.0.0.1:12345", "localhost", "http://example.test", http.StatusForbidden},
			{"local request", "[::1]:12345", "[::1]:18643", "", http.StatusServiceUnavailable},
		} {
			t.Run(route.method+"/"+test.name, func(t *testing.T) {
				r := httptest.NewRequest(route.method, "http://"+test.host+route.path, nil)
				r.RemoteAddr = test.remote
				if test.origin != "" {
					r.Header.Set("Origin", test.origin)
				}
				w := httptest.NewRecorder()
				server.ServeHTTP(w, r)
				if w.Code != test.status {
					t.Fatalf("HTTP %d, want %d: %s", w.Code, test.status, w.Body)
				}
			})
		}
	}
}
