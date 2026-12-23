package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
	"foldport/internal/shared"
)

func TestSharedHistory(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "sessions")
	if err := os.MkdirAll(filepath.Join(dir, "project"), 0700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, "project", "date_writer.jsonl")
	const source = `{"type":"session","id":"writer"}
{"type":"message","id":"old","message":{"role":"user","content":"outside"}}
{"type":"message","id":"u","parentId":"old","message":{"role":"user","content":"Check the build"}}
{"type":"message","id":"sibling","parentId":"u","message":{"role":"assistant","content":"unrelated"}}
{"type":"message","id":"cmd","parentId":"u","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private"},{"type":"toolCall","id":"a","name":"bash","arguments":{"command":"build"}}]}}
{"type":"message","id":"r","parentId":"cmd","message":{"role":"toolResult","toolCallId":"a","content":[{"type":"text","text":"测试 failed: alpha beta"}]}}
{"type":"message","id":"end","parentId":"r","message":{"role":"assistant","content":"repair needed"}}
{"type":"message","id":"later","parentId":"end","message":{"role":"user","content":"outside"}}
`
	if err := os.WriteFile(journal, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	token := func(owner string) string { return strings.Repeat(owner, 10) }
	keys := map[string]string{}
	for _, owner := range []string{"writer", "reader", "viewer"} {
		keys[owner] = fmt.Sprintf("%x", sha256.Sum256([]byte(token(owner))))
	}
	digest, _ := json.Marshal(keys)
	config := filepath.Join(state, "config.json")
	profile := fmt.Sprintf(`{"plugins":[{"use":"archive","config":{"retention":"0s"}},{"use":"retrieve"},{"use":"search"},{"use":"expand"},{"use":"mcp"},{"use":"shared_history","config":{"space":"team","sessions_dir":%q,"member_sha256":%s}}],"routes":{"POST /mcp":{"endpoint":"mcp"}}}`, dir, digest)
	cfg := fmt.Sprintf(`{"upstream":"http://127.0.0.1:1","default_profile":"test","storage_groups":["work","scratch"],"profiles":{"test":%s,"other":%s}}`, profile, profile)
	if err := os.WriteFile(config, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *gateway.Server {
		srv, err := gateway.Open(config, state, plugins.Registry())
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	groups, err := archive.OpenGroups(state, []string{"work", "scratch"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, ok := groups.Store("scratch")
	if !ok {
		groups.Close()
		t.Fatal("missing scratch group")
	}
	refs, err := store.PutBatch(context.Background(), "reader", []archive.Original{{Kind: "tool_output", Text: "alpha localproof"}}, 0)
	groups.Close()
	if err != nil {
		t.Fatal(err)
	}
	srv := open()
	defer func() { srv.Close() }()
	type args = map[string]any
	invoke := func(owner, name string, a args, fail bool, headers ...string) string {
		t.Helper()
		if a == nil {
			a = args{}
		}
		raw, _ := json.Marshal(a)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, raw)
		r := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", owner)
		r.Header.Set("X-Foldport-Share-Key", token(owner))
		if len(headers) == 0 || headers[0] != "X-Foldport-Profile" {
			r.Header.Set("X-Foldport-Profile", "test")
		}
		if owner == "reader" {
			r.Header.Set("X-Foldport-Storage-Group", "scratch")
		} else {
			r.Header.Set("X-Foldport-Storage-Group", "work")
		}
		for i := 0; i < len(headers); i += 2 {
			if headers[i+1] == "" {
				r.Header.Del(headers[i])
			} else {
				r.Header.Add(headers[i], headers[i+1])
			}
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var result struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Result.Content) == 0 || result.Result.IsError != fail {
			t.Fatalf("%s %s expected failure=%v got %s", owner, name, fail, w.Body)
		}
		txt := result.Result.Content[0].Text
		if strings.Contains(txt, "private") || strings.Contains(txt, "outside") || strings.Contains(txt, "unrelated") || strings.Contains(txt, token(owner)) {
			t.Fatalf("unshared text returned for %s", name)
		}
		return txt
	}
	const key = "X-Foldport-Share-Key"
	for _, credential := range []string{"", token("reader"), token("viewer"), token("reader"), ""} {
		r := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Foldport-Session", "reader")
		r.Header.Set("X-Foldport-Storage-Group", "scratch")
		if credential != "" {
			r.Header.Set(key, credential)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var rpc struct {
			Result struct {
				Tools []struct {
					Name, Description string
					InputSchema       json.RawMessage
				}
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rpc) != nil {
			t.Fatal(w.Body)
		}
		catalog := map[string]string{}
		for _, tool := range rpc.Result.Tools {
			catalog[tool.Name] = tool.Description + string(tool.InputSchema)
		}
		member := credential == token("reader")
		for _, name := range []string{"foldport_shared_publish", "foldport_shared_search", "foldport_shared_list", "foldport_shared_revoke", "foldport_mount", "foldport_unmount", "foldport_history"} {
			if (catalog[name] != "") != member {
				t.Fatalf("unexpected %s visibility for member=%t", name, member)
			}
		}
		for _, name := range []string{"foldport_search", "search_context", "foldport_retrieve", "foldport_expand", "foldport_search_batch", "search_context_batch", "foldport_retrieve_batch"} {
			wantMount := member && !strings.HasSuffix(name, "_batch")
			if catalog[name] == "" || strings.Contains(catalog[name], `"mount"`) != wantMount || strings.Contains(catalog[name], "With mount") != wantMount {
				t.Fatalf("unexpected %s schema for member=%t", name, member)
			}
		}
	}
	for _, headers := range [][]string{{key, ""}, {key, "", key, token("viewer")}, {key, token("reader")}, {"X-Foldport-Session", "reader"}, {"Origin", "http://localhost"}, {"X-Foldport-Parent-Session", "writer"}, {"X-Foldport-Request-Kind", "advisor"}} {
		invoke("reader", "foldport_shared_list", nil, true, headers...)
	}
	publish := func(a args) string {
		t.Helper()
		var rec shared.Record
		if err := json.Unmarshal([]byte(invoke("writer", "foldport_shared_publish", a, false)), &rec); err != nil || rec.Owner != "writer" || rec.ID == "" {
			t.Fatal(rec, err)
		}
		return rec.ID
	}
	index := publish(args{"title": "Index only", "summary": "build status"})
	invoke("reader", "foldport_mount", args{"share_id": index}, true)
	pub := args{"title": "Pipeline", "summary": "build status", "start_entry": "u", "end_entry": "end", "readers": []string{"reader"}}
	invoke("viewer", "foldport_shared_publish", pub, true)
	id := publish(pub)
	grant := args{"share_id": id}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{"reader", "viewer"} {
		var records []shared.Record
		if err := json.Unmarshal([]byte(invoke(member, "foldport_shared_search", args{"query": "PIPELINE status"}, false)), &records); err != nil || len(records) != 1 || records[0].ID != id || records[0].Authorized != (member == "reader") {
			t.Fatalf("index: %+v %v", records, err)
		}
		if invoke(member, "foldport_shared_search", args{"query": "alpha"}, false) != "[]" {
			t.Fatal("searched raw data before mount")
		}
	}
	if !strings.Contains(invoke("reader", "foldport_shared_list", args{"before_id": id}, false), index) {
		t.Fatal("lost older record")
	}
	invoke("viewer", "foldport_mount", grant, true)
	invoke("reader", "foldport_shared_revoke", grant, true)
	mount := func() string {
		var m shared.Mount
		if err := json.Unmarshal([]byte(invoke("reader", "foldport_mount", grant, false)), &m); err != nil || m.ID == "" || m.Share != id {
			t.Fatal(m, err)
		}
		return m.ID
	}
	mid := mount()
	srv.Close()
	srv = open()
	read := args{"mount": mid, "ref": "r"}
	invoke("viewer", "foldport_retrieve", read, true)
	invoke("reader", "foldport_retrieve", read, true, "X-Foldport-Profile", "other")
	invoke("reader", "foldport_retrieve", args{"mount": mid, "ref": "old"}, true)
	for _, name := range []string{"foldport_search", "search_context"} {
		hit := invoke("reader", name, args{"mount": mid, "query": "alpha"}, false)
		if !strings.Contains(hit, `"ref":"r"`) || strings.Contains(hit, "localproof") {
			t.Fatal(hit)
		}
		for _, headers := range [][]string{nil, {key, ""}} {
			local := invoke("reader", name, args{"query": "alpha"}, false, headers...)
			if !strings.Contains(local, refs[0]) || strings.Contains(local, "beta") {
				t.Fatal(local)
			}
		}
		batch := invoke("reader", name+"_batch", args{"items": []args{{"query": "alpha"}}}, false)
		if !strings.Contains(batch, refs[0]) || strings.Contains(batch, "beta") {
			t.Fatal(batch)
		}
		invoke("reader", name+"_batch", args{"items": []args{{"query": "alpha", "mount": mid}}}, true)
	}
	if got := invoke("reader", "foldport_retrieve_batch", args{"items": []args{{"ref": refs[0]}}}, false); !strings.Contains(got, "localproof") {
		t.Fatal(got)
	}
	invoke("reader", "foldport_retrieve", read, true, key, "")
	hit := invoke("reader", "foldport_search", args{"mount": mid, "query": "测试", "ref": "r"}, false)
	if !strings.Contains(hit, `"line":2`) {
		t.Fatal(hit)
	}
	history := invoke("reader", "foldport_history", args{"mount": mid, "ref": "r", "before": 1, "after": 1}, false)
	if strings.Contains(history, "Check the build") || !strings.Contains(history, "Tool call a bash") || !strings.Contains(history, "repair needed") {
		t.Fatal(history)
	}
	if got := invoke("reader", "foldport_history", args{"mount": mid, "limit": 2}, false); !strings.Contains(got, `"next_before_id":"r"`) {
		t.Fatal(got)
	}
	if got := invoke("reader", "foldport_history", args{"mount": mid, "before_id": "r"}, false); !strings.Contains(got, "Check the build") || strings.Contains(got, "repair needed") {
		t.Fatal(got)
	}
	read["offset"] = len("Tool result a\n") + 1
	invoke("reader", "foldport_retrieve", read, true)
	delete(read, "offset")
	page := func(tool, ref string) string {
		t.Helper()
		var body strings.Builder
		next := args{"mount": mid, "ref": ref, "max_bytes": 17}
		for next != nil {
			var part struct {
				Text string
				Next *struct {
					Arguments args
					Tool      string
				} `json:"next_call"`
			}
			if err := json.Unmarshal([]byte(invoke("reader", tool, next, false)), &part); err != nil || len(part.Text) == 0 || len(part.Text) > 17 || body.Len() > 4096 {
				t.Fatal(part, err)
			}
			body.WriteString(part.Text)
			next = nil
			if part.Next != nil {
				next = part.Next.Arguments
				if next["mount"] != mid || part.Next.Tool != tool || next["offset"] != float64(body.Len()) {
					t.Fatal(next)
				}
			}
		}
		return body.String()
	}
	if got := page("foldport_retrieve", "r"); got != "Tool result a\n测试 failed: alpha beta" {
		t.Fatal(got)
	}
	var expanded []shared.Entry
	if err := json.Unmarshal([]byte(page("foldport_expand", id)), &expanded); err != nil || len(expanded) != 4 || expanded[2].ID != "r" {
		t.Fatal(expanded, err)
	}
	invoke("reader", "foldport_expand", args{"mount": mid, "ref": index}, true)
	old := mid
	mid = mount()
	invoke("reader", "foldport_retrieve", read, true)
	if mid == old {
		t.Fatal("old mount revived")
	}
	invoke("reader", "foldport_unmount", args{"mount": mid}, false)
	read["mount"] = mid
	invoke("reader", "foldport_retrieve", read, true)
	read["mount"] = mount()
	invoke("writer", "foldport_shared_revoke", grant, false)
	read["offset"] = 4
	invoke("reader", "foldport_retrieve", read, true)
	invoke("reader", "foldport_mount", grant, true)
	if got := invoke("viewer", "foldport_shared_list", nil, false); strings.Contains(got, id) {
		t.Fatal("revoked entry still discoverable")
	}
}
