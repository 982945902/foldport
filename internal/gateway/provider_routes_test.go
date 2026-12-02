package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestProviderRoutesPinStreamingGeneration(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
		if len(parts) != 2 || r.Header.Get("Authorization") != "Bearer client-key" || r.Header.Get("X-Foldport-Profile") != "" {
			http.Error(w, "invalid upstream path or headers", http.StatusBadRequest)
			return
		}
		name, path := parts[0], parts[1]
		switch path {
		case "v1/models":
			fmt.Fprint(w, name)
		case "v1/responses":
			var payload struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Model != "auto/client-model" {
				http.Error(w, "client model changed", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", name)
			w.(http.Flusher).Flush()
			if r.Header.Get("X-Test-Stream") == "hold" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, "data: %s finished\n\n", name)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	state := t.TempDir()
	config := filepath.Join(state, "foldport.json")
	writeConfig := func(backend, provider string) {
		t.Helper()
		data := fmt.Sprintf(`{
			"default_provider":"primary", "default_profile":"default",
			"providers":{
				"primary":{"base_url":%q,"endpoints":{"relay":{"auth":"passthrough"}}},
				"selected":{"base_url":%q,"endpoints":{"relay":{"auth":"passthrough"}}}
			},
			"profiles":{
				"default":{"plugins":[{"use":"proxy"}],"routes":{"/v1/":{"endpoint":"proxy"}}},
				"selected":{
					"provider":%q,
					"plugins":[{"use":"proxy"},{"use":"responses"},{"use":"archive","config":{"retention":"0s"}}],
					"workflows":{"chat":{"nodes":[{"id":"capture","op":"archive.capture"}],"output":"capture"}},
					"routes":{"GET /v1/models":{"endpoint":"proxy"},"POST /v1/responses":{"endpoint":"responses","workflow":"chat"}}
				}
			}
		}`, upstream.URL+"/primary", upstream.URL+"/"+backend, provider)
		if err := os.WriteFile(config, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("old", "selected")
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	front := httptest.NewServer(srv)
	defer front.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	request := func(method, path, profile string, hold bool) *http.Response {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"model":"auto/client-model","input":[{"role":"user","content":"hello"}],"stream":true}`)
		}
		r, err := http.NewRequestWithContext(ctx, method, front.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer client-key")
		if profile != "" {
			r.Header.Set("X-Foldport-Profile", profile)
			r.Header.Set("X-Foldport-Session", "provider-test")
		}
		if hold {
			r.Header.Set("X-Test-Stream", "hold")
		}
		resp, err := front.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			defer resp.Body.Close()
			data, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s %s returned %d: %s", method, path, resp.StatusCode, data)
		}
		return resp
	}
	checkModels := func(profile, want string) {
		t.Helper()
		resp := request(http.MethodGet, "/v1/models", profile, false)
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil || string(got) != want {
			t.Fatalf("profile %q model catalog came from %q, want %q (%v)", profile, got, want, err)
		}
	}
	checkModels("", "primary")
	checkModels("selected", "old")
	stream := request(http.MethodPost, "/v1/responses", "selected", true)
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	if head, err := reader.ReadString('\n'); err != nil || head != "data: old\n" {
		t.Fatalf("unexpected first event %q (%v)", head, err)
	}

	writeConfig("new", "missing")
	if err := srv.Reload(); err == nil || !strings.Contains(err.Error(), `unknown provider "missing"`) {
		t.Fatalf("reload should reject missing provider: %v", err)
	}
	checkModels("selected", "old")
	writeConfig("new", "selected")
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}
	checkModels("selected", "new")
	fresh := request(http.MethodPost, "/v1/responses", "selected", false)
	defer fresh.Body.Close()
	if data, err := io.ReadAll(fresh.Body); err != nil || !strings.Contains(string(data), "data: new finished\n") {
		t.Fatalf("fresh request used the wrong provider: %q (%v)", data, err)
	}
	close(release)
	if data, err := io.ReadAll(reader); err != nil || !strings.Contains(string(data), "data: old finished\n") {
		t.Fatalf("reload disrupted the existing stream: %q (%v)", data, err)
	}
}
