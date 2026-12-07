package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"foldport/internal/provider"
)

func TestBackgroundSummariesApplyTogether(t *testing.T) {
	store := triggerStore(t)
	const summary = "The previous investigation recorded the initial evidence, decision, and pending verification."
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, summary)
	}))
	t.Cleanup(model.Close)
	policy := DefaultPolicy()
	policy.Author, policy.TokenTrigger = "model", true
	policy = policy.WithWindow(100000, nil).WithCompactionBoundary("old-boundary")
	s, err := NewSummarizer(SummarizerConfig{
		ModelSpec:  provider.ModelSpec{URL: model.URL, Model: "summary-test"},
		BatchApply: true, AutoTargetTokens: 8192,
	}, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	const oldRanges = 8
	initial := `{"input":[{"role":"user","content":"start"}`
	for i := range oldRanges {
		initial += fmt.Sprintf(`,{"role":"assistant","content":%q},{"role":"user","content":"next task"}`, strings.Repeat(fmt.Sprintf("prior evidence %02d ", i), 1200))
	}
	initial += fmt.Sprintf(`,{"role":"user","content":%q}]}`, strings.Repeat("current task ", 2000))
	toolTurn := strings.TrimSuffix(initial, `]}`) +
		`,{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"latest result"}]}`
	newTurn := strings.TrimSuffix(toolTurn, `]}`) +
		`,{"role":"assistant","content":"completed"},{"role":"user","content":"new question"},{"role":"developer","content":"request metadata"}]}`
	project := func(session, body string, p Policy) ([]byte, bool) {
		t.Helper()
		out, started, err := s.Project(ctx, store, session, 0, []byte(body), p)
		if err != nil {
			t.Fatal(err)
		}
		return out, started
	}
	prepare := func(session string) {
		t.Helper()
		if out, started := project(session, initial, policy); !started || string(out) != initial {
			t.Fatal("eligible history should start a job without delaying or rewriting the request")
		}
		s.wg.Wait()
	}
	age := func(session string, elapsed time.Duration) {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.jobs[summaryOwner{store, session}].ready[0].readyAt = time.Now().Add(-elapsed)
	}
	assertFolds := func(out []byte, want int) {
		t.Helper()
		var body struct{ Input []json.RawMessage }
		if err := json.Unmarshal(out, &body); err != nil {
			t.Fatal(err)
		}
		folds := 0
		for _, item := range body.Input {
			if SummaryRef(item) != "" && bytes.Contains(item, []byte(summary)) {
				folds++
			}
		}
		if folds != want || !bytes.Contains(out, []byte(`"output":"latest result"`)) {
			t.Fatalf("got %d summaries, want %d with the active tool output intact", folds, want)
		}
	}

	t.Run("coalesce before new user turn", func(t *testing.T) {
		const session = "coalesce"
		prepare(session)
		if out, started := project(session, toolTurn, policy); !started || string(out) != toolTurn {
			t.Fatal("a tool continuation should preserve the prefix while generating a second batch")
		}
		s.wg.Wait()
		if out, started := project(session, newTurn, policy); started || string(out) != newTurn {
			t.Fatal("a quick follow-up should allow the ready batches to accumulate")
		}
		age(session, summaryBatchAge+time.Second)
		if out, _ := project(session, toolTurn, policy); string(out) != toolTurn {
			t.Fatal("waiting through the minimum age should preserve an active tool turn")
		}
		folded, _ := project(session, newTurn, policy)
		assertFolds(folded, oldRanges)
		if replayed, _ := project(session, newTurn, policy); !bytes.Equal(replayed, folded) {
			t.Fatal("the committed batch should replay with the same prefix")
		}
	})

	for _, tc := range []struct {
		name    string
		p       Policy
		elapsed time.Duration
	}{
		{name: "pressure", p: policy.WithWindow(54000, nil)},
		{name: "compaction boundary", p: policy.WithCompactionBoundary("new-boundary")},
		{name: "deadline", p: policy, elapsed: summaryMaxDelay + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepare(tc.name)
			if tc.elapsed != 0 {
				age(tc.name, tc.elapsed)
			}
			folded, _ := project(tc.name, toolTurn, tc.p)
			assertFolds(folded, autoFoldBatchSize)
			s.wg.Wait()
		})
	}

	t.Run("revised branch", func(t *testing.T) {
		const session = "fork"
		prepare(session)
		changed := strings.Replace(toolTurn, `"content":"start"`, `"content":"different branch"`, 1)
		if out, started := project(session, changed, policy.WithCompactionBoundary("branch")); !started || string(out) != changed {
			t.Fatal("a changed branch should generate its own summaries without applying the old batch")
		}
		s.wg.Wait()
	})
}

func TestSubmittedFoldBatchWaitsForSavingsOrPressure(t *testing.T) {
	userTurn := []item{{user: true}, {kind: "instruction"}}
	toolTurn := []item{{user: true}, {kind: "result"}}
	for _, tc := range []struct {
		name    string
		age     time.Duration
		tokens  int
		savings int
		items   []item
		want    string
	}{
		{"aged small batch on user turn", 4 * time.Minute, 120000, 5000, userTurn, ""},
		{"just below minimum savings", 4 * time.Minute, 30000, minAutoSavings - 1, userTurn, ""},
		{"aged large batch during tool turn", 4 * time.Minute, 120000, 12000, toolTurn, ""},
		{"recent large batch", summaryBatchAge - time.Second, 120000, 12000, userTurn, ""},
		{"mature large batch", summaryBatchAge, 120000, 12000, userTurn, "turn_boundary"},
		{"immediate pressure", 0, 425000, 5000, toolTurn, "pressure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := submittedFoldBatchReason(tc.age, 500000, tc.tokens, tc.savings, tc.items); got != tc.want {
				t.Fatalf("publication reason = %q, want %q", got, tc.want)
			}
		})
	}
}
