package gateway_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/promptstats"
)

func TestResponsesPayloadGuard(t *testing.T) {
	image := fmt.Sprintf(`[{"type":"input_image","image_url":"data:image/png;base64,%s"}]`, strings.Repeat("YWJj", 1024))
	tool := fmt.Sprintf(`{"type":"function_call_output","call_id":"c","output":%s}`, image)
	retryBody := "original upstream rejection\n"
	for _, tc := range []struct {
		name, item                    string
		limit, rejects, status, count int
		pointer, replay, partial      bool
		replaySession                 string
	}{
		{name: "proactive", item: tool, limit: 1024, status: 200, count: 1, pointer: true, replay: true},
		{name: "upstream", item: tool, rejects: 1, status: 200, count: 2, pointer: true, replay: true},
		{name: "second rejection", item: tool, rejects: 2, status: 413, count: 2, pointer: true, replay: true},
		{name: "unshrinkable local", item: fmt.Sprintf(`{"role":"user","content":%q}`, strings.Repeat("x", 2048)), limit: 1024, status: 413, count: 0},
		{name: "unshrinkable upstream", item: `{"role":"user","content":"normal traffic"}`, rejects: 1, status: 413, count: 1},
		{name: "normal", item: `{"role":"user","content":"normal traffic"}`, limit: 1024, status: 200, count: 1},
		{name: "authorized replay", item: tool, status: 200, count: 1, replay: true, replaySession: "owner"},
		{name: "another session", item: tool, status: 200, count: 1, replay: true, replaySession: "other"},
		{name: "stream failure", item: tool, status: 200, count: 1, partial: true, replay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan []byte, 4)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.ContentLength != int64(len(body)) {
					t.Errorf("invalid outbound body: %v, Content-Length %d, actual %d", err, r.ContentLength, len(body))
				}
				requests <- body
				if len(requests) <= tc.rejects {
					w.Header().Set("X-Rejection", strconv.Itoa(len(requests)))
					http.Error(w, strings.TrimSpace(retryBody), http.StatusRequestEntityTooLarge)
					return
				}
				if tc.partial {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"type\":\"response.failed\"}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"status":"completed","usage":{"input_tokens":17}}`)
			}))
			defer upstream.Close()
			state := t.TempDir()
			config := filepath.Join(state, "config.json")
			data := fmt.Sprintf(`{"upstream":%q,"default_profile":"test","profiles":{"test":{
				"plugins":[{"use":"responses","config":{"max_outbound_bytes":%d,"context_replay":%t,"context_replay_session":%q}},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"mcp"}],
				"routes":{"POST /v1/responses":{"endpoint":"responses"},"POST /mcp":{"endpoint":"mcp"}}
			}}}`, upstream.URL, tc.limit, tc.replay, tc.replaySession)
			if err := os.WriteFile(config, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			srv, err := gateway.Open(config, state, plugins.Registry())
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			post := func(path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Foldport-Session", "owner")
				if path == "/v1/responses" {
					r.Header.Set("X-Bili-Plugin", "omp")
					r.Header.Set("X-Bili-Plugin-Conversation", "owner")
					r.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
					r.Header.Set("X-Foldport-Request-Kind", "main")
				}
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				return w
			}
			original := fmt.Sprintf(`{"model":"test", "tools":[{"type":"function","name":"foldport_retrieve"}],"input":[%s]}`, tc.item)
			w := post("/v1/responses", strings.Replace(original, `{`, `{"biliJevHostSession":"owner",`, 1))
			if w.Code != tc.status || len(requests) != tc.count {
				t.Fatalf("status %d, attempts %d, response %s", w.Code, len(requests), w.Body)
			}
			if tc.rejects > 0 && tc.status == 413 && (w.Body.String() != retryBody || w.Header().Get("X-Rejection") != strconv.Itoa(tc.count)) {
				t.Fatalf("upstream rejection was changed: headers %v, body %s", w.Header(), w.Body)
			}
			var sent []byte
			for i := range tc.count {
				sent = <-requests
				if !json.Valid(sent) || (i == 0 && (tc.rejects > 0 || !tc.pointer) && !bytes.Equal(sent, []byte(original))) {
					t.Fatalf("outbound attempt %d changed the request unexpectedly", i+1)
				}
			}
			if tc.count > 0 && w.Header().Get("X-Foldport-Forwarded-Bytes") != strconv.Itoa(len(sent)) {
				t.Fatalf("forwarded byte count %q for %d bytes", w.Header().Get("X-Foldport-Forwarded-Bytes"), len(sent))
			}
			if tc.pointer {
				var body struct {
					Input []struct {
						Output, Type string
						CallID       string `json:"call_id"`
					}
				}
				if err := json.Unmarshal(sent, &body); err != nil || len(body.Input) != 1 || body.Input[0].Type != "function_call_output" || body.Input[0].CallID != "c" || !archive.IsToolPointer(body.Input[0].Output) {
					t.Fatalf("invalid archived output: %v, %s", err, sent)
				}
				ref, _, _ := strings.Cut(strings.TrimPrefix(body.Input[0].Output, archive.ToolHeader), "]")
				result := post("/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_retrieve","arguments":{"ref":%q,"max_bytes":8192}}}`, ref))
				var receipt struct {
					Result struct{ Content []struct{ Text string } }
				}
				var recovered struct{ Text string }
				if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &receipt) != nil || len(receipt.Result.Content) != 1 || json.Unmarshal([]byte(receipt.Result.Content[0].Text), &recovered) != nil || recovered.Text != image {
					t.Fatalf("archive did not return exact image data: HTTP %d", result.Code)
				}
			}
			db, err := sql.Open("sqlite3", filepath.Join(state, promptstats.Filename)+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var metric []byte
			metricErr := db.QueryRow(`SELECT snapshot FROM prompt_metrics WHERE storage_group='default' AND session='owner'`).Scan(&metric)
			if tc.status == 200 && !tc.partial {
				var snapshot promptstats.Snapshot
				if metricErr != nil || json.Unmarshal(metric, &snapshot) != nil || snapshot.ProviderInputTokens == nil || *snapshot.ProviderInputTokens != 17 {
					t.Fatalf("missing final provider metrics: %v, %s", metricErr, metric)
				}
				var final struct {
					Tools json.RawMessage
					Input []json.RawMessage
				}
				if err := json.Unmarshal(sent, &final); err != nil || len(final.Input) != 1 {
					t.Fatalf("invalid final request: %v", err)
				}
				if want := promptstats.Tokens(promptstats.Weight(final.Tools) + promptstats.Weight(final.Input[0])); snapshot.SentTokens != want {
					t.Fatalf("sent tokens %d; final request measures %d", snapshot.SentTokens, want)
				}
				if tc.pointer && snapshot.Parts["pointers"] == 0 {
					t.Fatalf("archived output was not counted as a pointer: %s", metric)
				}
			} else if !errors.Is(metricErr, sql.ErrNoRows) {
				t.Fatalf("unexpected metrics for failed request: %v", metricErr)
			}
			replay, err := promptstats.ReadReplay(context.Background(), db, "default", "owner", w.Header().Get("X-Foldport-Request-ID"))
			if tc.replay && tc.replaySession != "other" && tc.status == 200 && !tc.partial {
				if err != nil || !bytes.Equal(replay, sent) {
					t.Fatalf("replay differs from final request: %v", err)
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("unexpected replay: %v", err)
			}
		})
	}
}
