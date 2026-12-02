package gateway_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestOMPHandoffUsesCompletedProjection(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Foldport-Omp-Tip") != "" || r.Header.Get("X-Foldport-Omp-Boundary") != "" {
			t.Error("local OMP branch metadata reached the provider")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.Header.Get("X-Test-Mode") {
		case "failed":
			fmt.Fprint(w, "event: response.failed\ndata: {}\n\n")
		case "early-close":
			fmt.Fprint(w, "event: response.completed\ndata: {}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			fmt.Fprint(w, "event: response.completed\ndata: {}\n\n")
		}
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
	  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},
	    {"use":"history","config":{"trigger_bytes":200,"keep_recent":1,"block_bytes":200,"summary_bytes":1200}},
	    {"use":"expand"}],
	  "workflows":{"turn":{"nodes":[{"id":"fold","op":"history.project"}],"output":"fold"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"turn"},"GET /archive/expand":{"endpoint":"history.original"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.Open(config, state, plugins.Registry())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	proxy := httptest.NewServer(srv)
	defer proxy.Close()
	const owner = "omp-session"
	const sourcePath = "/_foldport/omp/handoff-source"
	original := "Bluebird decision. " + strings.Repeat("汉字", 250)
	long := fmt.Sprintf(`{"model":"example","input":[{"role":"user","content":%q},{"role":"assistant","content":"Approved."},{"role":"user","content":"Current task"}],"stream":true}`, original)
	post := func(body, tip, boundary, mode string) *http.Response {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/responses", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Foldport-Session", owner)
		r.Header.Set("X-Test-Mode", mode)
		if tip != "" {
			r.Header.Set("X-Foldport-Omp-Tip", tip)
		}
		if boundary != "" {
			r.Header.Set("X-Foldport-Omp-Boundary", boundary)
		}
		response, err := proxy.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(response.Body)
			t.Fatalf("POST failed: %d %s", response.StatusCode, raw)
		}
		return response
	}
	get := func(session, path, origin string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil)
		r.RemoteAddr = "127.0.0.1:34567"
		r.Header.Set("X-Foldport-Session", session)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("GET %s got %d, want %d: %s", path, w.Code, want, w.Body)
		}
		return w
	}
	read := func(path string) promptstats.HandoffSource {
		t.Helper()
		var source promptstats.HandoffSource
		if err := json.Unmarshal(get(owner, path, "", http.StatusOK).Body.Bytes(), &source); err != nil {
			t.Fatal(err)
		}
		return source
	}

	stream := post(long, "before", "", "early-close")
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\n" {
			break
		}
	}
	// The upstream stream is still open when OMP handles the completed event.
	source := read(sourcePath)
	stream.Body.Close()
	if source.Tip != "before" || len(source.Folds) != 1 {
		t.Fatalf("want one accepted fold from the completed request: %+v", source)
	}
	fold := source.Folds[0]
	if !strings.Contains(fold.Text, "Bluebird decision") || !utf8.ValidString(fold.Text) || len(fold.Text) > 384 {
		t.Fatalf("unexpected bounded excerpt: %q", fold.Text)
	}
	if raw := get(owner, "/archive/expand?ref="+fold.Ref, "", http.StatusOK).Body.String(); !strings.Contains(raw, original) {
		t.Fatal("the handoff ref did not expand to the original history")
	}

	const short = `{"model":"example","input":"Current task","stream":true}`
	for _, request := range []struct{ tip, boundary, mode string }{
		{"failed", "", "failed"},
		{"", "", ""}, // OMP's compaction / side request
		{"after", "checkpoint", ""},
	} {
		r := post(short, request.tip, request.boundary, request.mode)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
	}
	if current := read(sourcePath); current.Tip != source.Tip || len(current.Folds) != 1 || current.Folds[0] != fold {
		t.Fatalf("side, failed or post-compact request replaced the source: %+v", current)
	}
	if current := read(sourcePath + "?boundary=checkpoint"); current.Tip != "after" || len(current.Folds) != 0 {
		t.Fatalf("post-compact request is not scoped to its own boundary: %+v", current)
	}
	get("omp-sibling", sourcePath, "", http.StatusNoContent)
	get(owner, sourcePath, "http://localhost", http.StatusForbidden)
}
