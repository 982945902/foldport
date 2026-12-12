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
	"sync/atomic"
	"testing"
	"time"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/provider"
)

func TestAssistedHistory(t *testing.T) {
	const generated = "Build evidence identified RETRY_LIMIT=3. Deployment remains pending."
	const submitted = "The primary model recorded the actual investigation and the pending deployment."
	const decl = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history offers"}`
	const continuation = `,{"type":"function_call","name":"lookup","call_id":"live","arguments":"{}"},{"type":"function_call_output","call_id":"live","output":"keep latest"}`
	const constraint = "Never change the active service"
	const fact = "RETRY_LIMIT=3. Deployment remains pending."
	old := fmt.Sprintf(`{"role":"assistant","content":%q}`, strings.Repeat("a ", 3500)+fact)
	paired := `{"type":"function_call","name":"build","arguments":"{}","call_id":"test"}, ` + "\n" + fmt.Sprintf(`{"type":"function_call_output","call_id":"test","output":%q}`, strings.Repeat("result ", 3300)+"验证 "+fact)
	initial := fmt.Sprintf(`{"tools":[%s],"input":[{"role":"user","content":"start"},%s,{"role":"user","content":%q},%s,{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"active"}`, decl, old, constraint, paired, strings.Repeat("tail", 25500))
	ids := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	for _, scenario := range []string{"ignored", "partial", "majority", "race", "fork", "compact", "new boundary before publication", "memory changed", "failure"} {
		t.Run(scenario, func(t *testing.T) {
			var calls atomic.Int32
			var auxiliary atomic.Int64
			store := triggerStore(t)
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var in struct{ Messages []struct{ Content string } }
				raw, err := io.ReadAll(r.Body)
				auxiliary.Add(int64(textTokens(raw)))
				if err != nil || json.Unmarshal(raw, &in) != nil || len(in.Messages) != 2 {
					t.Error("invalid model request")
					return
				}
				text := in.Messages[1].Content
				if scenario == "memory changed" && !strings.Contains(in.Messages[0].Content, "why alternatives were rejected") {
					t.Error("worker missed the current decision policy")
				}
				if text != "["+paired+"]" && (text != "["+old+"]" || scenario == "partial") {
					t.Error("model received a protected or already covered range")
				}
				if scenario == "failure" {
					http.Error(w, "unavailable", 503)
					return
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, generated)
			}))
			t.Cleanup(model.Close)
			p := DefaultPolicy().WithWindow(43000, &Nudges{}).WithCompactionBoundary("before")
			p.Author, p.KeepRecent, p.TokenTrigger, p.ReplayOfferNotices = "model", 3, true, true
			if scenario == "memory changed" {
				p.Memory = &ompwire.Memory{Revision: "old", Kinds: ompwire.Rejected}
			}
			s, err := NewSummarizer(SummarizerConfig{ModelSpec: provider.ModelSpec{Model: "summary", URL: model.URL}, FallbackAfterOffer: true}, p, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			ctx := context.Background()
			project := func(wire string, wantStart bool) []byte {
				t.Helper()
				out, started, err := s.Project(ctx, store, scenario, 0, []byte(wire+`]}`), p)
				if err != nil || started != wantStart || !json.Valid(out) || !bytes.Contains(out, []byte(constraint)) {
					t.Fatalf("started=%v want %v, err=%v, invalid or unprotected response", started, wantStart, err)
				}
				return out
			}
			first := project(initial, false)
			offers := ids.FindAllString(string(first), -1)
			if scenario == "memory changed" && !bytes.Contains(first, []byte("why alternatives were rejected")) {
				t.Fatal("foreground summary did not receive the current policy")
			}
			if len(offers) != 2 || !bytes.Equal(first, project(initial, false)) || calls.Load() != 0 {
				t.Fatal("first offer or exact retry started a worker or changed prefix")
			}
			submit := func(i int) {
				t.Helper()
				if _, err := SubmitSummary(ctx, store, scenario, 0, p, offers[i], "", submitted); err != nil {
					t.Fatal(err)
				}
			}
			wire := initial + continuation
			switch scenario {
			case "fork":
				out := project(strings.Replace(wire, "start", "other", 1), false)
				if bytes.Contains(out, []byte(generated)) || calls.Load() != 0 {
					t.Fatal("changed branch inherited assistance")
				}
				return
			case "compact":
				p = p.WithCompactionBoundary("after")
				project(wire, false)
				return
			case "partial":
				submit(0)
			case "majority":
				submit(1)
				out := project(wire, false)
				if !bytes.Contains(out, []byte(submitted)) || !bytes.Contains(out, []byte(old)) {
					t.Fatal("primary model solved the backlog but its selection was lost")
				}
				return
			}
			inFlight := project(wire, true)
			if !bytes.Contains(inFlight, []byte(paired)) {
				t.Fatal("started job changed the active request")
			}
			s.wg.Wait()
			if scenario == "race" {
				submit(1)
			}
			if scenario == "new boundary before publication" {
				p = p.WithCompactionBoundary("after")
			}
			if scenario == "memory changed" {
				p.Memory = &ompwire.Memory{Revision: "new", Kinds: ompwire.Open}
			}
			out := project(wire, false)
			if !bytes.Contains(out, []byte(continuation[1:])) {
				t.Fatal("lost current tool call or output")
			}
			if scenario == "memory changed" {
				if bytes.Contains(out, []byte(generated)) || bytes.Contains(out, []byte("why alternatives were rejected")) || !bytes.Contains(out, []byte("Retain unresolved errors")) {
					t.Fatal("replayed an outdated offer or published an invalidated summary")
				}
				return
			}
			if scenario == "failure" || scenario == "new boundary before publication" {
				if !bytes.Contains(out, []byte(paired)) || !bytes.Contains(out, []byte(old)) || bytes.Contains(out, []byte(generated)) {
					t.Fatal("unexpected rewrite after failure or compact")
				}
				return
			}
			if scenario == "race" || scenario == "partial" {
				if bytes.Count(out, []byte(submitted)) != 1 || bytes.Count(out, []byte(generated)) != 1 {
					t.Fatal("manual and generated folds did not coexist")
				}
			}
			if scenario == "partial" && calls.Load() != 1 {
				t.Fatal("re-summarized submitted range")
			}
			if bytes.Contains(out, []byte(paired)) || bytes.Contains(out, []byte(old)) || len(out) >= len(wire) {
				t.Fatal("did not reclaim both ranges")
			}
			var result struct{ Input []json.RawMessage }
			if err := json.Unmarshal(out, &result); err != nil {
				t.Fatal(err)
			}
			for i, want := range map[int]string{1: old, 3: paired} {
				ref := SummaryRef(result.Input[i])
				e, err := store.Get(ctx, scenario, ref)
				if err != nil || e.Text != "["+want+"]" {
					t.Fatalf("unrecoverable original at %d: %v", i, err)
				}
			}
			if again := project(wire, false); !bytes.Equal(again, out) {
				t.Fatal("unstable replay after successful publication")
			}
			if scenario == "ignored" {
				baseline := p.WithWindow(p.window, &Nudges{})
				manual := func(wire string) []byte {
					out, _, err := ProjectWithOffers(ctx, store, "control", 0, []byte(wire+`]}`), baseline)
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				before := textTokens(manual(initial)) + textTokens(manual(wire))
				after := textTokens(first) + textTokens(inFlight) + int(auxiliary.Load())
				for i := range 4 {
					wire += fmt.Sprintf(`,{"role":"user","content":"follow-up %d"}`, i)
					control, candidate := manual(wire), project(wire, false)
					if !bytes.Contains(control, []byte(fact)) || !bytes.Contains(candidate, []byte(fact)) {
						t.Fatal("missing evidence on replay")
					}
					before += textTokens(control)
					after += textTokens(candidate)
				}
				if after >= before {
					t.Fatal("assisted input exceeded manual input including auxiliary requests")
				}
				t.Logf("6 forwarded requests, estimated input tokens manual=%d assisted=%d including auxiliary=%d", before, after, auxiliary.Load())
			}
		})
	}
}

func TestSummarySelectionByNetInput(t *testing.T) {
	var body []byte
	var items []item
	var units []archive.FoldOffer
	for i, n := range []int{5000, 20000, 11000, 30000, 7000, 25000, 11000, 100000} {
		start := len(body)
		body = append(body, strings.Repeat("x", 4*n)...)
		items = append(items, item{start: start, end: len(body)}, item{kind: "instruction"})
		units = append(units, archive.FoldOffer{First: 2 * i, Past: 2*i + 1, StartRef: fmt.Sprint(i), Body: body[start:]})
	}
	cfg := SummarizerConfig{MaxInputBytes: 128 << 10, MaxOutputTokens: 768}
	for _, tc := range []struct {
		wanted int
		want   string
	}{{100000, "3512"}, {40000, "35"}} {
		inputs, savings := summaryInputs(body, items, units, DefaultPolicy(), cfg, tc.wanted)
		var got string
		for _, part := range inputs {
			got += part.start
		}
		if got != tc.want || savings <= 0 {
			t.Fatalf("selected %s for %d, want %s", got, tc.wanted, tc.want)
		}
	}
	p := DefaultPolicy()
	p.MemoryItems = map[int]ompwire.NoteKinds{4: ompwire.Milestone}
	inputs, _ := summaryInputs(body, items, units, p, cfg, 5000)
	if len(inputs) != 1 || inputs[0].start != "2" || !inputs[0].settled {
		t.Fatal("a verified experiment should be reclaimed before unreviewed work")
	}
}

func TestSummarySelectionRetainsShortTail(t *testing.T) {
	p := DefaultPolicy()
	p.BlockBytes = 40 << 10
	var body []byte
	var units []archive.FoldOffer
	var items []item
	for i, size := range []int{45, 50, 10} {
		lo := len(body)
		body = append(body, bytes.Repeat([]byte("X"), size<<10)...)
		units = append(units, archive.FoldOffer{First: i, Past: i + 1, Body: body[lo:]})
		items = append(items, item{start: lo, end: len(body)})
	}
	inputs, _ := summaryInputs(body, items, units, p, SummarizerConfig{MaxInputBytes: 100 << 10, MaxOutputTokens: 768}, 30000)
	if len(inputs) != 2 || len(inputs[0].source) != 60<<10 || len(inputs[1].source) != 45<<10 {
		t.Fatal("stranded the final eligible span")
	}
}

func TestAssistedHistoryRejectsUnsafeConfiguration(t *testing.T) {
	p := DefaultPolicy()
	p.Author = "model"
	p.TokenTrigger = true
	cfg := SummarizerConfig{FallbackAfterOffer: true, ModelSpec: provider.ModelSpec{URL: "http://127.0.0.1:1", Model: "test"}}
	for _, batch := range []bool{false, true} {
		cfg.BatchApply, p.ReplayOfferNotices = batch, batch
		if s, err := NewSummarizer(cfg, p, nil); err == nil {
			_ = s.Close()
			t.Fatal("accepted incompatible fallback configuration")
		}
	}
}

func TestHistoryScannerOffsetsAndDeltas(t *testing.T) {
	input := `[{"role":"user","content":"原文"}]`
	wire := []byte(" \n{\"metadata\":" + input + ", \"input\" : " + input + "}\t")
	lo, hi, err := inputRange(wire)
	if err != nil || string(wire[lo:hi]) != input || lo != bytes.LastIndex(wire, []byte(input)) {
		t.Fatal("scanner lost input offsets")
	}
	for _, key := range []string{`"input":[]`, `"previous_response_id":"old"`, `"conversation":"old"`} {
		if _, hi, err := inputRange([]byte(`{"input":` + input + `,` + key + `}`)); hi != 0 || err != nil {
			t.Fatalf("eligible delta %s", key)
		}
	}
	if _, _, err := inputRange(append(wire, '!')); err == nil {
		t.Fatal("accepted trailing data")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	cancel()
	if _, err := readItems(ctx, wire, lo, hi, 0, false); err != context.Canceled {
		t.Fatal("ignored cancellation")
	}
}

func TestHistoryRetainsVisibleTailAfterToolProjection(t *testing.T) {
	store := triggerStore(t)
	ctx := context.Background()
	p := DefaultPolicy().WithWindow(50000, &Nudges{})
	p.Author, p.TokenTrigger, p.KeepRecent = "model", true, 1
	p.ToolSavings = map[int]int{3: 19900}
	wire := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":%q},{"role":"assistant","content":%q},{"type":"function_call","call_id":"x","name":"eval","arguments":"{}"},{"type":"function_call_output","call_id":"x","output":%q},{"role":"user","content":"current"}]}`, strings.Repeat("task", 30000), strings.Repeat("done", 6000), strings.Repeat("text", 20000))
	_, offered, err := ProjectWithOffers(ctx, store, "visible-tail", 0, wire, p)
	if err != nil || offered {
		t.Fatalf("a small projected result displaced the most recent evidence: offered=%v, err=%v", offered, err)
	}
}
