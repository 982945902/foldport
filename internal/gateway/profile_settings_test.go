package gateway_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestProfileSettingsRouteAndPersist(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.Path)
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	routes := `{"plugins":[{"use":"proxy"}],"routes":{"/v1/":{"endpoint":"proxy"},"/mcp":{"endpoint":"proxy"}}}`
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"migrated","storage_groups":["work","scratch"],"default_storage_group":"work","profiles":{"migrated":%s,"summary":%s}}`, upstream.URL, routes, routes)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *gateway.Server {
		t.Helper()
		s, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	s := open()
	request := func(method, path, owner, group, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", owner)
		r.Header.Set("X-Foldport-Profile", "migrated")
		r.Header.Set("X-Foldport-Storage-Group", group)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	check := func(owner, group, profile string) {
		t.Helper()
		for _, path := range []string{"/v1/responses", "/mcp"} {
			w := request("POST", path, owner, "", "", `{}`)
			if w.Code != http.StatusOK || w.Body.String() != path ||
				w.Header().Get("X-Foldport-Profile") != profile || w.Header().Get("X-Foldport-Storage-Group") != group {
				t.Fatalf("%s for %q: HTTP %d, headers %v, body %s", path, owner, w.Code, w.Header(), w.Body)
			}
		}
	}
	const endpoint = "/_foldport/profiles"
	change := func(key, profile, origin string, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"session": key, "profile": profile})
		if err != nil {
			t.Fatal(err)
		}
		w := request("POST", endpoint, "", "", origin, string(body))
		if w.Code != want {
			t.Fatalf("change %q to %q: HTTP %d, want %d: %s", key, profile, w.Code, want, w.Body)
		}
	}
	if w := request("POST", "/mcp", "pilot", "scratch", "", `{}`); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	check("control", "work", "migrated")
	pilot := fmt.Sprintf("%x", sha256.Sum256([]byte("pilot")))
	change(pilot, "summary", "http://other.local", http.StatusForbidden)
	change(pilot, "unknown", "", http.StatusBadRequest)
	check("pilot", "scratch", "migrated")
	change(pilot, "summary", "", http.StatusOK)
	check("pilot", "scratch", "summary")
	check("control", "work", "migrated")
	change(pilot, "migrated", "", http.StatusOK)
	change("", "summary", "", http.StatusOK)
	check("pilot", "scratch", "migrated")
	check("control", "work", "summary")
	check("", "work", "migrated")

	s.Close()
	s = open()
	check("control", "work", "summary")
	check("pilot", "scratch", "migrated")
	change(pilot, "", "", http.StatusOK)
	check("pilot", "scratch", "summary")
	change("", "", "", http.StatusOK)
	check("pilot", "scratch", "migrated")
	check("control", "work", "migrated")
}
