package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"foldport/internal/provider"
)

const gapTestSummary = "The previous investigation recorded the initial evidence and the proposed verification approach."

func TestSummaryGapAuditCandidatesAndFallback(t *testing.T) {
	ctx := context.Background()
	p := DefaultPolicy()
	source := fmt.Sprintf(`{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"developer","content":"Must preserve developer.go"},{"type":"function_call_output","call_id":"call_test","output":"Must preserve tool.go"},{"type":"reasoning","content":"Must preserve reasoning.go"}`,
		"TODO: repair `old.go`\nTODO: review stale wording\nDo not edit `catalog.go`\nTODO: verify `worker.go`\nKeep `wireDecoder` and existing.go.\nMust copy password=privateValue\n```\nTODO: copy fenced.go\n```",
		"Completed: repair `old.go`\nCancelled: review stale wording")
	fits := func(string) bool { return true }
	base := gapTestSummary + " It also records existing.go."
	local := p.auditSummary(ctx, source, "", base, fits)
	for _, want := range []string{"Do not edit `catalog.go`", "TODO: verify `worker.go`", "wireDecoder"} {
		if !strings.Contains(local, want) {
			t.Errorf("missing %q in %q", want, local)
		}
	}
	for _, excluded := range []string{"old.go", "stale wording", "fenced.go", "privateValue", "developer.go", "tool.go", "reasoning.go"} {
		if strings.Contains(local, excluded) {
			t.Errorf("unexpected candidate %q in %q", excluded, local)
		}
	}
	if strings.Count(local, "existing.go") != 1 || local != p.auditSummary(ctx, source, "", base, fits) {
		t.Fatalf("audit duplicated a covered identifier or produced unstable output: %q", local)
	}
	if out := p.auditSummary(ctx, source, "", base, func(candidate string) bool { return len(candidate) <= len(base) }); out != base {
		t.Fatalf("byte budget changed summary: %q", out)
	}
	p.MaxSummaryChars = len(base)
	if out := p.auditSummary(ctx, source, "", base, fits); out != base {
		t.Fatalf("character budget changed summary: %q", out)
	}
	p.MaxSummaryChars = DefaultPolicy().MaxSummaryChars
	p.GapAuditJudge = gapTestJudge(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		for _, excluded := range []string{gapTestSummary, "old.go", "privateValue", "fenced.go", "developer.go", "tool.go", "reasoning.go"} {
			if bytes.Contains(raw, []byte(excluded)) {
				t.Errorf("unnecessary evidence sent to Jev: %q", excluded)
			}
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	})
	if out := p.auditSummary(ctx, source, "", base, fits); out != local {
		t.Fatalf("Jev failure changed local fallback: %q", out)
	}
	p.GapAuditJudge = gapTestJudge(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct{ State map[string]struct{ Kind string } }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		for id, candidate := range req.State {
			if candidate.Kind == "identifier" {
				fmt.Fprintf(w, `{"answers":{%q:{"type":"choice","choice":"drop","confidence":0.95}}}`, id)
				return
			}
		}
		t.Error("expected a standalone identifier candidate")
	})
	if out := p.auditSummary(ctx, source, "", base, fits); strings.Contains(out, "wireDecoder") || !strings.Contains(out, "worker.go") {
		t.Fatalf("Jev should be able to exclude a candidate without replacing text: %q", out)
	}
}

func gapTestJudge(t *testing.T, handler http.HandlerFunc) provider.Model {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	catalog, err := provider.NewCatalog(map[string]provider.Definition{"jev": {
		BaseURL: server.URL, Endpoints: map[provider.Protocol]provider.EndpointConfig{provider.SystemOne: {Path: "/judge", Auth: "none"}},
	}}, map[string]provider.ModelConfig{"audit": {Provider: "jev", Endpoint: provider.SystemOne, Model: "audit"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	model, err := catalog.Model("audit", provider.SystemOne)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

func TestSummaryGapAuditManualProjection(t *testing.T) {
	ctx := context.Background()
	store := triggerStore(t)
	for _, tool := range []string{"foldport_submit_summary", "compress"} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/enabled=%t", tool, enabled), func(t *testing.T) {
				p := DefaultPolicy()
				p.Author, p.TriggerBytes, p.BlockBytes, p.KeepRecent = "model", 100, 100, 1
				p.SummaryGapAudit, p.QuietReceipts = enabled, true
				old := "TODO: verify `worker.go`\n" + strings.Repeat("retained investigation evidence ", 48)
				body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":%q,"description":"Foldport history"}],"input":[{"role":"user","content":"begin"},{"role":"assistant","content":%q},{"role":"user","content":"continue"}]}`, tool, old)
				out, err := Project(ctx, store, t.Name(), 0, body, p)
				if err != nil {
					t.Fatal(err)
				}
				pattern := `o_[A-Za-z0-9_-]{11}`
				if tool == "compress" {
					pattern = authoredRef + "–" + authoredRef
				}
				offer := regexp.MustCompile(pattern).FindString(string(out))
				if offer == "" {
					t.Fatalf("no offer for %s", tool)
				}
				submit := func(summary string) (string, error) {
					if tool != "compress" {
						return SubmitSummary(ctx, store, t.Name(), 0, p, offer, "", summary)
					}
					refs, err := Compress(ctx, store, t.Name(), 0, p, offer+"\n"+summary)
					if err != nil {
						return "", err
					}
					return refs[0], nil
				}
				ref, err := submit(gapTestSummary)
				if err != nil || ref == "" {
					t.Fatalf("submit %q, %v", ref, err)
				}
				if retry, err := submit(gapTestSummary); err != nil || retry != ref {
					t.Fatalf("repeat %q, %v", retry, err)
				}
				if _, err := submit(gapTestSummary + " Different facts."); err == nil {
					t.Fatal("changed submission should not reuse the receipt")
				}
				if tool != "compress" {
					args := fmt.Sprintf(`{"summaries":[{"offer_id":%q,"summary":%q}]}`, offer, gapTestSummary)
					receipt := fmt.Sprintf(`{"results":[{"offer_id":%q,"ref":%q}]}`, offer, ref)
					body = fmt.Appendf(body[:len(body)-2], `,{"type":"function_call","name":"foldport_submit_summary","call_id":"call_audit","arguments":%q},{"type":"function_call_output","call_id":"call_audit","output":%q}]}`, args, receipt)
				}
				out, err = Project(ctx, store, t.Name(), 0, body, p)
				if err != nil || !bytes.Contains(out, []byte(gapTestSummary)) || bytes.Contains(out, []byte("retained investigation evidence")) || bytes.Contains(out, []byte("TODO: verify `worker.go`")) != enabled {
					t.Fatalf("manual projection did not reflect audit state: %s (%v)", out, err)
				}
				if tool != "compress" && !bytes.Contains(out, []byte("Summary already present in fold")) {
					t.Fatal("verified receipt should compact with the original submission identity")
				}
			})
		}
	}
}

func TestSummaryGapAuditBackgroundGeneration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, gapTestSummary)
	}))
	t.Cleanup(server.Close)
	p := DefaultPolicy()
	p.SummaryGapAudit = true
	s, err := NewSummarizer(SummarizerConfig{ModelSpec: provider.ModelSpec{URL: server.URL, Model: "summary"}}, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	text := "Must keep the dispatch API stable\n" + strings.Repeat("investigation evidence ", 32)
	source := fmt.Appendf(nil, `{"role":"assistant","content":%q}`, text)
	owner := summaryOwner{store: triggerStore(t), session: t.Name()}
	if !s.start(context.Background(), owner, []summaryInput{{source: source}}, p, summaryReady{}) {
		t.Fatal("generation did not start")
	}
	s.wg.Wait()
	ready := s.ready(owner, time.Now())
	if ready[0] == nil || len(ready[0].parts) != 1 || !strings.Contains(ready[0].parts[0].summary, "Must keep the dispatch API stable") {
		t.Fatalf("missing audited fact in generated batch: %+v", ready[0])
	}
}
