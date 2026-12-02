package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"foldport/internal/archive"
	"foldport/internal/provider"
)

func TestSummarizerProjectsCompletedHistory(t *testing.T) {
	groups, err := archive.OpenGroups(t.TempDir(), []string{"test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = groups.Close() })
	store, _ := groups.Store("test")
	const summary = "Implemented the bounded retry. The targeted tests passed; pre-production verification is pending."
	const protected = "PROTECTED current request and its in-progress answer"
	var release sync.Once
	unblock := make(chan struct{})
	stopBlocking := func() { release.Do(func() { close(unblock) }) }
	sources := make(chan string, 2)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model    string
			Messages []struct{ Content string }
			Template map[string]bool `json:"chat_template_kwargs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Model != "group/foldport-summary" || len(payload.Messages) != 2 || payload.Template == nil || payload.Template["enable_thinking"] {
			http.Error(w, "invalid summary request", http.StatusBadRequest)
			return
		}
		sources <- payload.Messages[1].Content
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, summary)
	}))
	t.Cleanup(model.Close)
	p := DefaultPolicy()
	p.Author, p.TriggerBytes, p.BlockBytes = "model", 512, 256
	catalog, err := provider.NewCatalog(map[string]provider.Definition{
		"test": {BaseURL: model.URL, Endpoints: map[provider.Protocol]provider.EndpointConfig{provider.Chat: {Path: "/v1/chat/completions", Auth: "none"}}},
	}, map[string]provider.ModelConfig{
		"summary": {Provider: "test", Endpoint: provider.Chat, Model: "group/foldport-summary"},
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSummarizer(SummarizerConfig{ModelSpec: provider.ModelSpec{Ref: "summary"}, DisableThinking: true}, p, catalog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	t.Cleanup(stopBlocking)
	old := []byte(`{"role":"assistant","content":"ORIGINAL ` + strings.Repeat("retry log ", 100) + `"}`)
	body := []byte(`{"input":[{"role":"user","content":"first"},` + string(old) + `,{"role":"user","content":"current"},{"role":"assistant","content":` + fmt.Sprintf("%q", protected) + `}]}`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	project := func(session string, wire []byte, wantStart bool) []byte {
		t.Helper()
		out, started, err := s.Project(ctx, store, session, 0, wire, p)
		if err != nil {
			t.Fatal(err)
		}
		if started != wantStart {
			t.Fatalf("%s: background job started=%t, want %t", session, started, wantStart)
		}
		return out
	}
	for _, session := range []string{"match", "fork"} {
		if got := project(session, body, true); !bytes.Equal(got, body) {
			t.Fatalf("%s: first request changed while summary call was blocked", session)
		}
	}
	project("match", body, false)
	for range 2 {
		select {
		case source := <-sources:
			if source != "["+string(old)+"]" {
				t.Fatalf("unexpected source sent to the summary model: %q", source)
			}
		case <-ctx.Done():
			t.Fatal("summary request did not start")
		}
	}
	stopBlocking()
	s.wg.Wait()
	fork := bytes.Replace(body, []byte("ORIGINAL"), []byte("REVISED"), 1)
	if got := project("fork", fork, true); !bytes.Equal(got, fork) {
		t.Fatal("a summary was projected onto revised history")
	}
	got := project("match", body, false)
	if !bytes.Contains(got, []byte(summary)) || bytes.Contains(got, old) || !bytes.Contains(got, []byte(protected)) {
		t.Fatalf("unexpected projection: %s", got)
	}
	if again := project("match", body, false); !bytes.Equal(again, got) {
		t.Fatalf("committed projection changed: %s", again)
	}
	var wire struct{ Input []json.RawMessage }
	if err := json.Unmarshal(got, &wire); err != nil || len(wire.Input) != 4 {
		t.Fatalf("invalid projected input: %v", err)
	}
	original, err := Expand(ctx, store, "match", SummaryRef(wire.Input[1]))
	if err != nil || len(original) != 1 || !bytes.Equal(original[0], old) {
		t.Fatalf("original history was not recovered byte-for-byte: %s, %v", original, err)
	}
	if _, err := Compress(ctx, store, "match", 0, p, "m25300–m25410 Old range\n"+summary); err == nil || !strings.Contains(err.Error(), "If there is no current offer") {
		t.Fatalf("bare item numbers should return actionable guidance: %v", err)
	}
}
