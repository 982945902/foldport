package gateway_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func TestMigratedOffersKeepTheForwardedPrefix(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	state := t.TempDir()
	config := filepath.Join(state, "config.json")
	data := fmt.Sprintf(`{"upstream":%q,"default_profile":"migrated","profiles":{"migrated":{
	  "plugins":[{"use":"responses","config":{"context_tokens":43000}},{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"history","config":{"author":"model","token_trigger":true,"keep_recent":3,"replay_offer_notices":true,"batch_apply_submitted":true}},{"use":"mcp"}],
	  "workflows":{"manual":{"nodes":[{"id":"fold","op":"history.project"}],"output":"fold"}},
	  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"manual"},"POST /mcp":{"endpoint":"mcp"}}
	}}}`, upstream.URL)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *gateway.Server {
		t.Helper()
		srv, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	srv := open()
	defer func() { srv.Close() }()
	const owner = "migrated-offer-owner"
	post := func(path, session, boundary string, data []byte) []byte {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, bytes.NewReader(data))
		r.Header.Set("X-Foldport-Session", session)
		r.Header.Set("X-Foldport-Omp-Tip", "tip")
		if boundary != "" {
			r.Header.Set("X-Foldport-Omp-Boundary", boundary)
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	const tool = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history offers"}`
	const legacy = `{"type":"function","name":"compress","description":"Foldport legacy compression"}`
	type wire struct{ Input []json.RawMessage }
	project := func(session, boundary, choice string, input []string) wire {
		t.Helper()
		body := fmt.Appendf(nil, `{"model":"fixture","tools":[%s,%s],"tool_choice":%q,"input":[%s]}`, tool, legacy, choice, strings.Join(input, ","))
		out := post("/v1/responses", session, boundary, body)
		var decoded struct {
			wire
			Tools []json.RawMessage
		}
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("projected invalid Responses body: %v", err)
		}
		if len(decoded.Tools) != 1 || string(decoded.Tools[0]) != tool {
			t.Fatalf("structured declaration changed: %s", decoded.Tools)
		}
		return decoded.wire
	}
	assertPrefix := func(want, got wire) {
		t.Helper()
		if len(got.Input) < len(want.Input) {
			t.Fatal("projected input lost previously sent items")
		}
		for i, item := range want.Input {
			if !bytes.Equal(item, got.Input[i]) {
				t.Fatalf("previously sent input at index %d changed", i)
			}
		}
	}
	message := func(role, text string) string {
		return fmt.Sprintf(`{"role":%q,"content":%q}`, role, text)
	}
	old := strings.Repeat("older evidence ", 1650)
	warm := []string{message("user", "start"), message("assistant", old)}
	withoutOffers := project(owner, "initial", "auto", warm)
	if len(withoutOffers.Input) != len(warm) {
		t.Fatal("short warm-up unexpectedly contained a candidate notice")
	}
	input := append(warm, message("user", "begin another range"), message("assistant", strings.Repeat("second evidence ", 420)),
		message("user", strings.Repeat("recent instructions ", 4500)), message("assistant", "working"), message("user", "next step"))
	first := project(owner, "initial", "auto", input)
	assertPrefix(withoutOffers, first)
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	if len(first.Input) != len(input)+1 || len(pattern.Find(first.Input[len(input)])) == 0 {
		t.Fatal("expected one candidate notice at the end of the first offer")
	}
	input = append(input, message("assistant", "previous reply"), message("user", "continue"))
	quiet := project(owner, "initial", "none", input)
	assertPrefix(first, quiet)
	if len(quiet.Input) != len(input)+1 || string(quiet.Input[len(quiet.Input)-1]) != input[len(input)-1] {
		t.Fatal("historical notice was duplicated or moved to the end")
	}
	srv.Close()
	srv = open()
	assertPrefix(quiet, project(owner, "initial", "none", input))
	second := project(owner, "initial", "auto", input)
	assertPrefix(quiet, second)
	if len(second.Input) != len(quiet.Input)+1 || len(pattern.Find(second.Input[len(quiet.Input)])) == 0 {
		t.Fatal("next candidate notice was not appended")
	}
	const forkOwner = "forked-offer-owner"
	if got := project(forkOwner, "initial", "auto", input); len(got.Input) != len(input)+1 {
		t.Fatal("missing candidate notice before switching branches")
	}
	fork := append([]string(nil), input...)
	fork[1] = message("assistant", "history changed on a sibling branch")
	if got := project(forkOwner, "initial", "none", fork); len(got.Input) != len(fork) {
		t.Fatal("sibling branch received an unmatched candidate notice")
	}
	if got := project("other", "initial", "none", input); len(got.Input) != len(input) {
		t.Fatal("different session received the candidate notice")
	}
	if got := project(forkOwner, "compacted", "none", input); len(got.Input) != len(input) {
		t.Fatal("new compaction boundary reused the previous notice")
	}

	// Expire a grant on the active branch. A replayed notice cannot authorize
	// submission on its own, but a fresh proof of the same range may renew it.
	current := project(owner, "initial", "auto", input)
	assertPrefix(second, current)
	if len(current.Input) != len(second.Input) {
		t.Fatal("a repeated request at the same position changed the input")
	}
	ids := pattern.FindAllString(string(current.Input[len(current.Input)-1]), -1)
	if len(ids) != 2 {
		t.Fatalf("expected two advertised candidates, got %v", ids)
	}
	archiveDB, err := sql.Open("sqlite3", filepath.Join(state, "groups", "default", "archive.sqlite")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer archiveDB.Close()
	if _, err := archiveDB.Exec(`UPDATE history_fold_grants SET expires=? WHERE session=? AND id=?`, time.Now().Add(-time.Hour).UnixMicro(), owner, ids[0]); err != nil {
		t.Fatal(err)
	}
	const summary = "The earlier response contains the evidence and records the still-pending follow-up for the next turn."
	submit := func(id string) []byte {
		return post("/mcp", owner, "", fmt.Appendf(nil, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"foldport_submit_summary","arguments":{"summaries":[{"offer_id":%q,"summary":%q}]}}}`, id, summary))
	}
	if got := submit(ids[0]); !bytes.Contains(got, []byte("retry the same ID")) {
		t.Fatalf("expired candidate was not rejected: %s", got)
	}
	assertPrefix(current, project(owner, "initial", "none", input))
	firstReceipt := submit(ids[0])
	if !bytes.Contains(firstReceipt, []byte(`\"ref\":\"fp_`)) {
		t.Fatalf("revalidated candidate did not commit: %s", firstReceipt)
	}
	toolRound := append(input, `{"type":"function_call","call_id":"active","name":"lookup","arguments":"{}"}`,
		`{"type":"function_call_output","call_id":"active","output":"active tool result"}`)
	quiet = project(owner, "initial", "none", toolRound)
	assertPrefix(current, quiet)
	if got := submit(ids[1]); !bytes.Contains(got, []byte(`\"ref\":\"fp_`)) {
		t.Fatalf("second submission did not commit: %s", got)
	}
	if got := submit(ids[0]); !bytes.Equal(got, firstReceipt) {
		t.Fatalf("retry changed the original receipt: %s", got)
	}
	srv.Close()
	srv = open()
	assertPrefix(quiet, project(owner, "initial", "none", toolRound))
	if _, err := archiveDB.Exec(`UPDATE history_pending_folds SET submitted_at=? WHERE session=?`, time.Now().Add(-4*time.Minute).UnixMicro(), owner); err != nil {
		t.Fatal(err)
	}
	assertPrefix(quiet, project(owner, "initial", "none", toolRound))
	newTurn := append(toolRound, message("user", "next user request"))
	folded := project(owner, "initial", "none", newTurn)
	if len(folded.Input) != len(newTurn) || !bytes.Contains(folded.Input[1], []byte(summary)) ||
		!bytes.Contains(folded.Input[3], []byte(summary)) || string(folded.Input[len(toolRound)-1]) != toolRound[len(toolRound)-1] {
		t.Fatal("new user turn should apply both queued folds and preserve the previous tool result")
	}
	replayed := project(owner, "initial", "none", newTurn)
	assertPrefix(folded, replayed)
	if len(folded.Input) != len(replayed.Input) {
		t.Fatal("subsequent replay changed the applied batch")
	}

	const pressureOwner = "pressure-offer-owner"
	pressureInput := append([]string(nil), input...)
	previous := project(pressureOwner, "initial", "auto", pressureInput)
	if len(previous.Input) != len(pressureInput)+1 || pattern.Find(previous.Input[len(pressureInput)]) == nil {
		t.Fatal("first request under pressure did not get an offer notice")
	}
	for round := range 12 {
		pressureInput = append(pressureInput, message("user", fmt.Sprintf("continue pressure round %d", round)))
		current := project(pressureOwner, "initial", "auto", pressureInput)
		assertPrefix(previous, current)
		if len(current.Input) != len(pressureInput)+1 {
			t.Fatalf("pressure round %d reissued the offer notice", round)
		}
		previous = current
	}
	var raw []byte
	if err := archiveDB.QueryRow(`SELECT body FROM history_offer_notices WHERE session=?`, pressureOwner).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var journal struct {
		Boundary string `json:"boundary"`
		Notices  []struct {
			After   int    `json:"after"`
			Proof   string `json:"proof"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"notices"`
		Ranges [][2]int `json:"ranges,omitempty"`
	}
	if err := json.Unmarshal(raw, &journal); err != nil || len(journal.Notices) != 1 {
		t.Fatalf("invalid pressure notice journal: %v", err)
	}
	const budget = 24 << 10
	srv.Close()
	srv = open()
	for _, size := range []int{budget - 100, budget + 100} {
		journal.Notices[0].Message.Content += strings.Repeat("x", size-len(raw))
		var err error
		raw, err = json.Marshal(journal)
		if err != nil || len(raw) != size {
			t.Fatalf("prepare %d-byte notice journal: size %d, %v", size, len(raw), err)
		}
		if _, err := archiveDB.Exec(`UPDATE history_offer_notices SET body=? WHERE session=?`, raw, pressureOwner); err != nil {
			t.Fatal(err)
		}
		preserved := project(pressureOwner, "initial", "none", pressureInput)
		pressureInput = append(pressureInput, message("user", "next high-pressure turn after restart"))
		current := project(pressureOwner, "initial", "auto", pressureInput)
		assertPrefix(preserved, current)
		if len(current.Input) != len(pressureInput)+1 {
			t.Fatalf("%d-byte journal appended another offer", size)
		}
	}
	compacted := project(pressureOwner, "new-boundary", "auto", pressureInput)
	if len(compacted.Input) != len(pressureInput)+1 || pattern.Find(compacted.Input[len(pressureInput)]) == nil {
		t.Fatal("new compaction boundary did not allow a fresh notice")
	}
}
