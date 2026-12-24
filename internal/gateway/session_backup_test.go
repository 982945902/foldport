package gateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestSessionSQLiteBackup(t *testing.T) {
	const session, neighbor = "trace-example", "another-conversation"
	const endpoint = "/_foldport/session-backup"
	entered := make(chan struct{}, 1)
	unblock := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Block") == "1" {
			entered <- struct{}{}
			<-unblock
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	defer close(unblock)

	openGateway := func(state string) *gateway.Server {
		t.Helper()
		config := filepath.Join(state, "config.json")
		body := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","storage_groups":["work"],"profiles":{"test":{
		  "plugins":[{"use":"responses"},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"expand"},{"use":"mcp"}],
		  "workflows":{"capture":{"nodes":[{"id":"archive","op":"archive.capture"}],"output":"archive"}},
		  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"capture"},"POST /mcp":{"endpoint":"mcp"},"GET /archive/expand":{"endpoint":"history.original"}}
		}}}`, upstream.URL)
		if err := os.WriteFile(config, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		server, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Close)
		return server
	}
	request := func(s *gateway.Server, method, path, id string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("X-Foldport-Session", id)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	status := func(w *httptest.ResponseRecorder, want int) {
		t.Helper()
		if w.Code != want {
			t.Fatalf("status %d, want %d: %.900s", w.Code, want, w.Body.String())
		}
	}
	mcp := func(s *gateway.Server, id, body string) *httptest.ResponseRecorder {
		return request(s, http.MethodPost, "/mcp", id, []byte(body), map[string]string{"Content-Type": "application/json"})
	}
	retrieve := func(s *gateway.Server, id, ref string) *httptest.ResponseRecorder {
		return mcp(s, id, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q}}}`, ref))
	}
	ctx := context.Background()
	state := t.TempDir()
	groups, err := archive.OpenGroups(state, []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := groups.Store("work")
	refs, err := store.PutBatch(ctx, session, []archive.Original{
		{Kind: "tool", Text: "trace portable original"},
		{Kind: "history_block", Text: `[{"role":"assistant","content":"trace folded original"}]`},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	neighborRefs, err := store.PutBatch(ctx, neighbor, []archive.Original{{Kind: "tool", Text: "neighbor private original"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := groups.Close(); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(state, "groups", "work", "archive.sqlite")
	db, err := sql.Open("sqlite3", archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO history_offers VALUES (?,1,2,'a','b',X'',X'5b5d',NULL);
		INSERT INTO history_summaries VALUES (?,?,'Trace topic','Trace summary','a','b');
		INSERT INTO jev_search_originals VALUES (?,?,'Trace output');`, session, session, refs[1], session, refs[0]); err != nil {
		t.Fatal(err)
	}
	metrics, err := promptstats.Open(filepath.Join(state, promptstats.Filename))
	if err != nil {
		t.Fatal(err)
	}
	if err := metrics.RecordHandoffSource(ctx, "work", session, "abc12345", time.Now(), promptstats.HandoffSource{Tip: "def12345", Folds: []promptstats.HandoffFold{{Ref: refs[0], Text: "trace handoff"}}}); err != nil {
		t.Fatal(err)
	}
	if err := metrics.Record(ctx, "work", session, promptstats.Snapshot{At: time.Now(), Model: "trace-model", SavedTokens: 10}, nil); err != nil {
		t.Fatal(err)
	}
	if err := metrics.Close(); err != nil {
		t.Fatal(err)
	}
	metricsDB, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename)+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer metricsDB.Close()
	fingerprint := sha256.Sum256([]byte("forwarded replacement"))
	if _, err := metricsDB.Exec(`INSERT INTO prompt_savings VALUES ('work',?,4,6),('other',?,70,80);
		INSERT INTO prompt_replacement_seen VALUES ('work',?,'root','history',?,24,8),('other',?,'root','history',?,28,8)`,
		session, session, session, fingerprint[:], session, fingerprint[:]); err != nil {
		t.Fatal(err)
	}
	assertAttribution := func(db *sql.DB, want int) {
		t.Helper()
		var totals, seen int
		if err := db.QueryRow(`SELECT count(*) FROM prompt_savings WHERE storage_group='work' AND session=? AND first_saved_tokens=4 AND replay_saved_tokens=6`, session).Scan(&totals); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT count(*) FROM prompt_replacement_seen WHERE storage_group='work' AND session=? AND lineage='root' AND kind='history' AND fingerprint=? AND original_weight=24 AND replacement_weight=8`, session, fingerprint[:]).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		if totals != want || seen != want {
			t.Fatalf("attribution rows: totals=%d replacements=%d, want %d", totals, seen, want)
		}
	}

	s := openGateway(state)
	for _, id := range []string{session, neighbor} {
		status(mcp(s, id, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), 200)
	}
	status(request(s, http.MethodGet, endpoint, "unknown", nil, nil), 404)
	status(request(s, http.MethodGet, endpoint, "", nil, nil), 400)
	status(request(s, http.MethodDelete, endpoint, session, nil, map[string]string{"Origin": "http://127.0.0.1"}), 403)

	stream := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		stream <- request(s, http.MethodPost, "/v1/responses", session, []byte(`{}`), map[string]string{"X-Test-Block": "1"})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached upstream")
	}
	status(request(s, http.MethodDelete, endpoint, session, nil, nil), 409)
	oldBackup := request(s, http.MethodGet, endpoint, neighbor, nil, nil)
	status(oldBackup, 200)
	if bytes.Contains(oldBackup.Body.Bytes(), []byte("prompt_replacement_seen")) {
		t.Fatal("unattributed session must still export the original backup schema")
	}
	unblock <- struct{}{}
	status(<-stream, 200)

	w := request(s, http.MethodGet, endpoint, session, nil, nil)
	status(w, 200)
	if got := w.Header().Get("Content-Type"); got != "application/vnd.sqlite3" {
		t.Fatalf("backup media type %q", got)
	}
	bundle := w.Body.Bytes()
	backupFile := filepath.Join(t.TempDir(), "backup.sqlite")
	if err := os.WriteFile(backupFile, bundle, 0600); err != nil {
		t.Fatal(err)
	}
	manifest, err := archive.InspectSessionBackup(ctx, backupFile)
	if err != nil || manifest.Session != session || manifest.Group != "work" {
		t.Fatalf("backup manifest %+v, %v", manifest, err)
	}
	if bytes.Contains(bundle, []byte("neighbor private original")) || !bytes.Contains(bundle, []byte("Trace output")) || !bytes.Contains(bundle, []byte("trace handoff")) {
		t.Fatal("backup has incorrect archive or handoff scope")
	}
	portable, err := sql.Open("sqlite3", backupFile+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer portable.Close()
	assertAttribution(portable, 1)
	for _, table := range []string{"prompt_savings", "prompt_replacement_seen", "prompt_steps"} {
		var n int
		if err := portable.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("backup attribution scope for %s: %d, %v", table, n, err)
		}
	}
	legacyFile := filepath.Join(t.TempDir(), "legacy.sqlite")
	if err := os.WriteFile(legacyFile, bundle, 0600); err != nil {
		t.Fatal(err)
	}
	legacyDB, err := sql.Open("sqlite3", legacyFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacyDB.Exec(`DROP TABLE prompt_savings; DROP TABLE prompt_replacement_seen; DROP TABLE prompt_steps`); err != nil {
		legacyDB.Close()
		t.Fatal(err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatal(err)
	}
	legacyBundle, err := os.ReadFile(legacyFile)
	if err != nil {
		t.Fatal(err)
	}

	put := func(s *gateway.Server, id, strategy string, body []byte) *httptest.ResponseRecorder {
		return request(s, http.MethodPut, endpoint, id, body, map[string]string{
			"Content-Type": "application/vnd.sqlite3", "X-Foldport-Storage-Strategy": strategy,
		})
	}
	status(put(s, neighbor, "", bundle), 409)
	status(put(s, session, "", []byte("corrupt file")), 400)
	status(put(s, session, "invalid", bundle), 400)
	status(put(s, session, "", bundle), 409)
	status(put(s, session, "shared", bundle), 204)
	status(put(s, session, "shared", legacyBundle), 409)
	if _, err := db.Exec(`UPDATE archive_entries SET body='different live content' WHERE session=? AND ref=?`, session, refs[0]); err != nil {
		t.Fatal(err)
	}
	status(put(s, session, "shared", bundle), 409)
	status(request(s, http.MethodDelete, endpoint, session, nil, nil), 204)
	assertAttribution(metricsDB, 0)
	if line, err := promptstats.ReadTimeline(ctx, metricsDB, "work", session); err != nil || len(line.Steps) != 0 {
		t.Fatalf("deleted session retained history: %+v, %v", line, err)
	}
	var otherGroup int
	if err := metricsDB.QueryRow(`SELECT count(*) FROM prompt_replacement_seen WHERE storage_group='other' AND session=?`, session).Scan(&otherGroup); err != nil || otherGroup != 1 {
		t.Fatalf("backup cleanup affected another storage group: %d, %v", otherGroup, err)
	}
	status(request(s, http.MethodDelete, endpoint, session, nil, nil), 204)
	if w := retrieve(s, session, refs[0]); strings.Contains(w.Body.String(), "trace portable original") || !strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("deleted reference still visible: %s", w.Body.String())
	}
	if w := retrieve(s, neighbor, neighborRefs[0]); !strings.Contains(w.Body.String(), "neighbor private original") {
		t.Fatalf("another session was affected: %s", w.Body.String())
	}
	status(put(s, session, "", bundle), 204)
	assertAttribution(metricsDB, 1)
	if line, err := promptstats.ReadTimeline(ctx, metricsDB, "work", session); err != nil || len(line.Steps) != 1 || !line.Steps[0].Detail {
		t.Fatalf("missing restored request: %+v, %v", line, err)
	}
	status(put(s, session, "", bundle), 204)
	w = retrieve(s, session, refs[0])
	if !strings.Contains(w.Body.String(), "trace portable original") || w.Header().Get("X-Foldport-Storage-Strategy") != "exclusive" {
		t.Fatalf("runtime did not use restored exclusive archive: %s", w.Body.String())
	}
	if w := request(s, http.MethodGet, "/archive/expand?ref="+refs[1], session, nil, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "trace folded original") {
		t.Fatalf("restored history could not expand: %d %s", w.Code, w.Body.String())
	}
	status(request(s, http.MethodPost, "/v1/responses", session, []byte(`{"model":"trace-model","input":"new content in private archive"}`), nil), 200)
	var sharedRows int
	if err := db.QueryRow(`SELECT count(*) FROM archive_entries WHERE session=?`, session).Scan(&sharedRows); err != nil || sharedRows != 0 {
		t.Fatalf("exclusive restore wrote shared archive: %d, %v", sharedRows, err)
	}
	privatePath := filepath.Join(state, "exclusive", fmt.Sprintf("%x.sqlite", sha256.Sum256([]byte(session))))
	private, err := sql.Open("sqlite3", privatePath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer private.Close()
	var privateBody string
	if err := private.QueryRow(`SELECT body FROM archive_entries WHERE ref=?`, refs[0]).Scan(&privateBody); err != nil || privateBody != "trace portable original" {
		t.Fatalf("exclusive SQLite content %q: %v", privateBody, err)
	}
	if err := private.QueryRow(`SELECT count(*) FROM archive_entries WHERE session=? AND body=?`, session, "new content in private archive").Scan(&sharedRows); err != nil || sharedRows != 1 {
		t.Fatalf("normal turn did not capture in exclusive archive: %d, %v", sharedRows, err)
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if w := retrieve(s, session, refs[0]); !strings.Contains(w.Body.String(), "trace portable original") {
		t.Fatalf("exclusive binding did not persist across reload: %s", w.Body.String())
	}
	status(request(s, http.MethodGet, endpoint, session, nil, nil), 200)
	status(request(s, http.MethodDelete, endpoint, session, nil, nil), 204)
	if err := private.QueryRow(`SELECT count(*) FROM archive_entries`).Scan(&sharedRows); err != nil || sharedRows != 0 {
		t.Fatalf("exclusive cleanup left rows: %d, %v", sharedRows, err)
	}

	fresh := openGateway(t.TempDir())
	status(put(fresh, session, "shared", bundle), 204)
	status(put(fresh, neighbor, "shared", oldBackup.Body.Bytes()), 204)
	if w := retrieve(fresh, session, refs[0]); !strings.Contains(w.Body.String(), "trace portable original") || w.Header().Get("X-Foldport-Storage-Strategy") != "" {
		t.Fatalf("fresh shared restore failed: %s", w.Body.String())
	}
	broken, err := sql.Open("sqlite3", backupFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broken.Exec(`INSERT INTO archive_entries VALUES ('another-conversation','forged','tool','foreign row',NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := broken.Close(); err != nil {
		t.Fatal(err)
	}
	forged, err := os.ReadFile(backupFile)
	if err != nil {
		t.Fatal(err)
	}
	status(put(fresh, session, "shared", forged), 400)
	if w := retrieve(fresh, session, refs[0]); !strings.Contains(w.Body.String(), "trace portable original") {
		t.Fatalf("invalid backup modified destination: %s", w.Body.String())
	}
}
