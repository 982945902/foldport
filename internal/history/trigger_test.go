package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"foldport/internal/archive"
	"foldport/internal/provider"
)

func triggerStore(t *testing.T) *archive.Store {
	t.Helper()
	groups, err := archive.OpenGroups(t.TempDir(), []string{"test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = groups.Close() })
	store, _ := groups.Store("test")
	return store
}

func TestTokenNudgeOffersBelowLegacyByteGate(t *testing.T) {
	store := triggerStore(t)
	p := DefaultPolicy()
	p.Author, p.TokenTrigger, p.KeepRecent, p.TriggerBytes = "model", true, 3, 2<<20
	p = p.WithWindow(50000, &Nudges{})
	ctx := context.Background()
	project := func(recent, archived, session string) []byte {
		t.Helper()
		body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"compress","description":"Foldport history"}],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"recent"}]}`, archived, recent)
		out, err := Project(ctx, store, session, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const marker = "Copy the full start and end refs"
	old := strings.Repeat("old ", 6000)
	if out := project(strings.Repeat("new ", 20000), old, "pressure"); bytes.Contains(out, []byte(marker)) {
		t.Fatal("unexpected nudge below the window pressure threshold")
	}
	recent := strings.Repeat("new ", 32000)
	if out := project(recent, strings.Repeat("old ", 3000), "small"); bytes.Contains(out, []byte(marker)) {
		t.Fatal("unexpected nudge below the reclaimable threshold")
	}
	out := project(recent, old, "pressure")
	rangeRefs := regexp.MustCompile(authoredRef + "–" + authoredRef).Find(out)
	if len(rangeRefs) == 0 || !bytes.Contains(out, []byte(marker)) {
		t.Fatal("window pressure should offer history well below the former 2 MiB gate")
	}
	const summary = "A retained handoff with enough evidence to explain the prior coding decision and pending verification."
	if _, err := Compress(ctx, store, "pressure", 0, p, string(rangeRefs)+"\n"+summary); err != nil {
		t.Fatal(err)
	}
	out = project(recent, old, "pressure")
	if !bytes.Contains(out, []byte(summary)) || bytes.Contains(out, []byte(old)) || bytes.Contains(out, []byte(marker)) {
		t.Fatal("prior summary should replay without another offer")
	}
}

func TestTokenNudgeSeparatesRangesAcrossProtectedItems(t *testing.T) {
	store := triggerStore(t)
	p := DefaultPolicy()
	p.Author, p.TokenTrigger, p.KeepRecent = "model", true, 3
	p = p.WithWindow(50000, &Nudges{})
	ctx := context.Background()
	const session = "protected-gap"
	const protected = "User instruction between the ranges"
	old := strings.Repeat("old ", 3000)
	body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"compress","description":"Foldport history"}],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"assistant","content":"end of first range"},{"role":"user","content":%q},{"role":"assistant","content":%q},{"role":"assistant","content":"end of second range"},{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"recent"}]}`, old, protected, old, strings.Repeat("now ", 32000))
	project := func() []byte {
		t.Helper()
		out, err := Project(ctx, store, session, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	offers := regexp.MustCompile(`(`+authoredRef+`)–(`+authoredRef+`)`).FindAllSubmatch(project(), -1)
	if len(offers) != 2 {
		t.Fatalf("want exactly two contiguous offers, got %v", len(offers))
	}
	const summary = "A retained handoff with enough evidence to explain the prior coding decision and pending verification."
	combined := string(offers[0][1]) + "–" + string(offers[1][2]) + "\n" + summary
	if _, err := Compress(ctx, store, session, 0, p, combined); err == nil || !strings.Contains(err.Error(), "ineligible item at input position 4") {
		t.Fatalf("crossing the protected user item should point out the gap: %v", err)
	}
	batch := string(offers[0][0]) + "\n" + summary + "\n" + string(offers[1][0]) + "\n" + summary
	refs, err := Compress(ctx, store, session, 0, p, batch)
	if err != nil || len(refs) != 2 {
		t.Fatalf("submit the two offered ranges in one call: %v, %v", refs, err)
	}
	for _, ref := range refs {
		items, err := Expand(ctx, store, session, ref)
		if err != nil || len(items) != 2 || !bytes.Contains(items[0], []byte(old)) {
			t.Fatalf("expected two original items per range: %d, %v", len(items), err)
		}
	}
	if out := project(); bytes.Count(out, []byte(summary)) != 2 || !bytes.Contains(out, []byte(protected)) || bytes.Contains(out, []byte(old)) {
		t.Fatal("both summaries should replay and the intervening user message should remain intact")
	}
}

func TestTokenNudgeStructuredGrantSurvivesQuietProjection(t *testing.T) {
	store := triggerStore(t)
	p := DefaultPolicy()
	p.Author, p.TokenTrigger, p.KeepRecent = "model", true, 3
	p = p.WithWindow(50000, &Nudges{})
	ctx := context.Background()
	const session = "structured-pressure"
	const summary = "A retained handoff with enough evidence to explain the prior coding decision and pending verification."
	const declaration = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}`
	old := strings.Repeat("old ", 6000)
	recent := strings.Repeat("new ", 32000)
	project := func(tools string, tail ...string) []byte {
		t.Helper()
		body := fmt.Appendf(nil, `{"tools":[%s],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"recent"}`, tools, old, recent)
		for _, item := range tail {
			body = append(body, ',')
			body = append(body, item...)
		}
		body = append(body, ']', '}')
		out, err := Project(ctx, store, session, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	offer := pattern.Find(project(declaration))
	if len(offer) == 0 || pattern.Find(project("")) != nil {
		t.Fatal("expected one nudge followed by a request without offers")
	}
	ref, err := SubmitSummary(ctx, store, session, 0, p, string(offer), "", summary)
	if err != nil || ref == "" {
		t.Fatalf("submit after no-nudge projection: %q, %v", ref, err)
	}
	if out := project(""); !bytes.Contains(out, []byte(summary)) || bytes.Contains(out, []byte(old)) {
		t.Fatal("expected the committed summary to replay after quiet projection")
	}
	args := fmt.Sprintf(`{"summaries":[{"offer_id":%q,"summary":%q}]}`, offer, summary)
	call := fmt.Sprintf(`{"type":"function_call","call_id":"call_followup","name":"foldport_submit_summary","arguments":%q}`, args)
	result := fmt.Sprintf(`{"results":[{"offer_id":%q,"ref":%q}]}`, offer, ref)
	receipt := fmt.Sprintf(`{"type":"function_call_output","call_id":"call_followup","output":%q}`, result)
	if out := project(declaration, call, receipt); bytes.Count(out, []byte(summary)) != 1 || !bytes.Contains(out, []byte(receipt)) || bytes.Contains(out, []byte(old)) {
		t.Fatal("token-triggered replay should send one summary and the original receipt")
	}
}

func TestPendingSubmittedFoldDoesNotReduceNudgePressure(t *testing.T) {
	store := triggerStore(t)
	p := DefaultPolicy().WithWindow(45000, &Nudges{})
	p.Author, p.TokenTrigger, p.BatchApplySubmitted, p.KeepRecent = "model", true, true, 1
	ctx := context.Background()
	const session = "pending-pressure"
	const summary = "The first range records evidence about the original request and pending verification."
	old := strings.Repeat("old ", 12000)
	other := strings.Repeat("new ", 9000)
	active := strings.Repeat("now ", 10500)
	body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":"next"},{"role":"assistant","content":%q},{"role":"user","content":%q}]}`, old, other, active)
	initial, offered, err := ProjectWithOffers(ctx, store, session, 0, body, p)
	if err != nil || !offered {
		t.Fatalf("expected initial offers, got %t, %v", offered, err)
	}
	offer := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`).Find(initial)
	if _, err := SubmitSummary(ctx, store, session, 0, p, string(offer), "", summary); err != nil {
		t.Fatal(err)
	}
	// Force a fresh cadence decision to check pressure with the summary pending.
	p = p.WithWindow(p.window, &Nudges{})
	projected, offered, err := ProjectWithOffers(ctx, store, session, 0, body, p)
	if err != nil || !offered || !bytes.Contains(projected, []byte(old)) || bytes.Contains(projected, []byte(summary)) {
		t.Fatalf("the live prompt should still trigger offers while the first summary is pending: offered=%t, %v", offered, err)
	}

	p.BatchApplySubmitted = false
	for range 2 {
		projected, err := Project(ctx, store, session, 0, body, p)
		if err != nil || bytes.Contains(projected, []byte(old)) || !bytes.Contains(projected, []byte(active)) || bytes.Count(projected, []byte(summary)) != 1 {
			t.Fatalf("disabling batching should apply the saved summary and keep the active input: %v", err)
		}
	}
}

func TestOfferCadenceAfterReplayInvalidation(t *testing.T) {
	const summary = "The earlier response records the original evidence and the follow-up left for the next turn."
	const notice = "Use foldport_submit_summary to summarize consumed history."
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11} \(items`)
	for _, transition := range []string{"omp compaction", "committed fold"} {
		t.Run(transition, func(t *testing.T) {
			store := triggerStore(t)
			ctx := context.Background()
			const session = "history"
			p := DefaultPolicy().WithWindow(500_000, &Nudges{}).WithCompactionBoundary("before")
			p.Author, p.TokenTrigger, p.ReplayOfferNotices, p.KeepRecent = "model", true, true, 3
			message := func(role, text string) string {
				return fmt.Sprintf(`{"role":%q,"content":%q}`, role, text)
			}
			input := []string{
				message("user", "first task"), message("assistant", strings.Repeat("old ", 170_000)),
				message("user", "second task"), message("assistant", strings.Repeat("kept", 60_000)),
				message("user", strings.Repeat("tail", 6_000)), message("assistant", "working"), message("user", "continue"),
			}
			project := func(choice string, wantOffer bool) []byte {
				t.Helper()
				body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"tool_choice":%q,"input":[%s]}`, choice, strings.Join(input, ","))
				out, offered, err := ProjectWithOffers(ctx, store, session, 0, body, p)
				visible := bytes.Contains(out, []byte(notice))
				if err != nil || offered != wantOffer || (wantOffer && !visible) {
					t.Fatalf("tool_choice=%s: new offer=%v, visible notice=%v, want %v (error: %v)", choice, offered, visible, wantOffer, err)
				}
				return out
			}
			initial := project("auto", true)
			if transition == "omp compaction" {
				p = p.WithCompactionBoundary("after")
				input = input[2:]
				if bytes.Contains(project("none", false), []byte(notice)) {
					t.Fatal("compaction should clear the old notice")
				}
			} else {
				id := strings.TrimSuffix(string(pattern.Find(initial)), " (items")
				if _, err := SubmitSummary(ctx, store, session, 0, p, id, "", summary); err != nil {
					t.Fatal(err)
				}
			}
			baseline := project("auto", transition == "omp compaction")
			if transition == "committed fold" && bytes.Contains(baseline, []byte(notice)) {
				t.Fatal("partially answering an offer must discard its stale notice without immediately issuing another")
			}
			if transition == "committed fold" && !bytes.Contains(baseline, []byte(summary)) {
				t.Fatal("expected the committed summary to replace the offered range")
			}
			input = append(input, message("user", strings.Repeat("more", nudgeCadence/2)))
			project("auto", false)
			input = append(input, message("user", strings.Repeat("more", nudgeCadence/2)))
			next := project("auto", true)
			if tokens := textTokens(next); tokens >= p.window*45/100 {
				t.Fatalf("offer returned at %d tokens, want below 45%% of the window", tokens)
			}
		})
	}
}

func TestForegroundBatchBounds(t *testing.T) {
	p := DefaultPolicy().WithWindow(500000, &Nudges{})
	for _, tc := range []struct {
		name          string
		age           time.Duration
		tokens, saved int
		want          string
	}{
		{"small", 59 * time.Second, 300000, 29999, ""},
		{"fraction", 0, 300000, 30000, "savings"},
		{"absolute", 0, 360000, 32000, "savings"},
		{"pressure", 0, 375000, 1, "pressure"},
		{"deadline", time.Minute, 300000, 1, "max_delay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.foregroundReason(tc.age, tc.tokens, tc.saved, []item{{kind: "result"}}); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	turn := []item{{user: true}, {kind: "instruction"}}
	if p.foregroundReason(0, 300000, 500, turn) != "turn_boundary" || p.WithOMPAgentTurn().foregroundReason(0, 300000, 500, turn) != "" {
		t.Fatal("automatic continuation must not masquerade as user input")
	}
}

func TestNudgeCadenceAndColdHistory(t *testing.T) {
	var n Nudges
	owner := summaryOwner{session: "growth"}
	for _, c := range []struct {
		tokens, pending int
		want            bool
	}{
		{50000, 30000, false},
		{72499, 50000, false},
		{72500, 49999, false},
		{72500, 50000, true},
		{85000, 65000, false},
		{95000, 65000, true},
		{85000, 65000, false},
		{107499, 65000, false},
		{107500, 65000, true},
	} {
		if got := n.offer(owner, 250000, c.pending, false, nudgeObservation{tokens: c.tokens}); got != c.want {
			t.Fatalf("tokens=%d pending=%d: nudge=%v, want %v", c.tokens, c.pending, got, c.want)
		}
	}
	if !n.offer(summaryOwner{session: "recovered"}, 1000000, 50000, false, nudgeObservation{tokens: 90000}) {
		t.Fatal("a restored session with enough eligible history should get an offer")
	}
}

func TestAdaptiveOfferCadence(t *testing.T) {
	var nudges Nudges
	owner := summaryOwner{session: "adaptive"}
	for i, step := range []struct {
		tokens, pending int
		early, want     bool
	}{
		{30000, 20000, false, false},
		{30000, 19999, true, false},
		{30000, 20000, true, true},
		{39999, 20000, true, false},
		{40000, 20000, true, true},
		{50000, 5000, true, true},
		{51000, 5000, false, false},
		{51000, 5000, true, false},
		{60000, 5000, true, true},
		{65000, 5000, false, true},
	} {
		if got := nudges.offer(owner, 100000, step.pending, step.early, nudgeObservation{tokens: step.tokens}); got != step.want {
			t.Fatalf("step %d: got offer %t, want %t", i, got, step.want)
		}
	}
}

func TestPressureNudgeCadence(t *testing.T) {
	var nudges Nudges
	owner := summaryOwner{session: "pressure"}
	for _, step := range []struct {
		tokens, pending int
		want            bool
	}{
		{64_999, 5_000, false},
		{65_000, 4_999, false},
		{65_000, 5_000, true},
		{65_000, 5_000, false},
		{87_499, 5_000, false},
		{87_500, 5_000, true},
		{87_500, 5_000, false},
		{64_999, 5_000, false},
		{65_000, 5_000, true},
	} {
		if got := nudges.offer(owner, 100_000, step.pending, false, nudgeObservation{tokens: step.tokens}); got != step.want {
			t.Fatalf("tokens=%d pending=%d: nudge=%v, want %v", step.tokens, step.pending, got, step.want)
		}
	}
}

func TestLowYieldOfferProjection(t *testing.T) {
	store := triggerStore(t)
	p := DefaultPolicy().WithWindow(50_000, &Nudges{})
	p.Author, p.TokenTrigger, p.KeepRecent = "model", true, 3
	p.ReplayOfferNotices = false
	project := func(words, projectedSavings int, want bool) {
		t.Helper()
		body := fmt.Appendf(nil, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":%q},{"role":"assistant","content":"keep"},{"role":"user","content":"recent"}]}`,
			strings.Repeat("old ", 7_000), strings.Repeat("new ", words))
		policy := p
		policy.ToolSavings = map[int]int{2: projectedSavings}
		_, offered, err := ProjectWithOffers(context.Background(), store, "low-yield", 0, body, policy)
		if err != nil || offered != want {
			t.Fatalf("tail=%d savings=%d: offered=%t, want %t, error=%v", words, projectedSavings, offered, want, err)
		}
	}
	project(26_000, 0, true)
	project(26_000, 2_000, false)
	project(26_000, 0, true)
	project(26_000, 2_000, false)
	project(26_000, 0, false)
	project(31_000, 0, true)
	project(31_000, 0, false)
}

func TestLowYieldOfferBackoff(t *testing.T) {
	const window, pending = 100_000, 50_000
	owner := summaryOwner{session: "low-yield"}
	var nudges Nudges
	for _, step := range []struct {
		name string
		nudgeObservation
		reset, want, hold bool
	}{
		{"first offer", nudgeObservation{65_000, 90_000, 0}, false, true, false},
		{"first small fold", nudgeObservation{65_000, 90_100, 100}, true, true, false},
		{"second small fold", nudgeObservation{65_000, 90_200, 200}, true, false, true},
		{"high water", nudgeObservation{75_000, 90_300, 200}, false, true, false},
		{"same high water", nudgeObservation{75_000, 90_300, 200}, true, false, true},
		{"organic growth", nudgeObservation{79_000, 112_800, 200}, true, true, false},
		{"productive fold", nudgeObservation{65_000, 112_800, 15_000}, true, true, false},
	} {
		if step.reset {
			nudges.resetCadence(owner)
		}
		if got := nudges.holdReissue(owner, window, false, step.nudgeObservation); got != step.hold {
			t.Fatalf("%s: hold reissue = %v, want %v", step.name, got, step.hold)
		}
		if got := nudges.offer(owner, window, pending, false, step.nudgeObservation); got != step.want {
			t.Fatalf("%s: issue offer = %v, want %v", step.name, got, step.want)
		}
		if step.want {
			nudges.recordOffer(owner, window, step.nudgeObservation)
		}
	}
}

func TestAutomaticTokenGateBatchesEligibleRanges(t *testing.T) {
	store := triggerStore(t)
	const summary = "The retry cap was fixed in retry.go, with a targeted test passing and pre verification still pending."
	requests := make(chan struct{}, 4)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests <- struct{}{}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, summary)
	}))
	t.Cleanup(model.Close)
	p := DefaultPolicy()
	p.Author, p.TokenTrigger = "model", true
	p = p.WithWindow(24000, nil)
	s, err := NewSummarizer(SummarizerConfig{ModelSpec: provider.ModelSpec{URL: model.URL, Model: "summary-test"}}, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	project := func(session string, oldWords, tailWords, imageBytes int, wantStart bool) []byte {
		t.Helper()
		body := fmt.Appendf(nil, `{"input":[{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":"other"},{"role":"assistant","content":%q},{"role":"user","content":[{"type":"input_text","text":%q},{"type":"input_image","image_url":%q}]},{"role":"assistant","content":"recent protected tail"}]}`, strings.Repeat("one ", oldWords), strings.Repeat("two ", oldWords), strings.Repeat("now ", tailWords), "data:image/jpeg;base64,"+strings.Repeat("A", imageBytes))
		out, started, err := s.Project(ctx, store, session, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		if started != wantStart {
			t.Fatalf("%s: background job started=%t, want %t", session, started, wantStart)
		}
		return out
	}
	project("no-benefit", 1800, 17000, 0, false)
	project("image-heavy", 3000, 200, 300000, false)
	project("small-overage", 3000, 6200, 0, false)
	s.wg.Wait()
	if len(requests) != 0 {
		t.Fatal("summary ran without enough text overage or reclaimable tokens")
	}
	if out := project("match", 3000, 12000, 0, true); bytes.Contains(out, []byte(summary)) {
		t.Fatal("first request should forward while the job runs")
	}
	s.wg.Wait()
	if len(requests) != 2 {
		t.Fatalf("want separate calls for two matching spans, got %d", len(requests))
	}
	if out := project("match", 3000, 12000, 0, false); bytes.Count(out, []byte(summary)) != 2 || !bytes.Contains(out, []byte("recent protected tail")) {
		t.Fatal("expected both summaries while retaining the active user turn")
	}
}

func TestLeadingDeveloperInstructionChangePreservesFoldAnchors(t *testing.T) {
	store := triggerStore(t)
	const session = "dev-prefix"
	const tool = `[{"type":"function","name":"foldport_submit_summary","description":"Submit Foldport summaries."}]`
	const saved = "Earlier CANN 9.2.1 baseline verified on .101 without graph update error 207019."
	oldBody := strings.Repeat("verbose verification output ", 220)
	makeReq := func(tools, devPrefix string) []byte {
		return fmt.Appendf(nil, `{"tools":%s,"input":[%s{"role":"user","content":"start"},{"role":"assistant","content":%q},{"role":"user","content":"follow-up"},{"role":"assistant","content":"recent"}]}`,
			tools, devPrefix, oldBody)
	}
	p := DefaultPolicy()
	p.Author = "model"
	p.TriggerBytes = 100
	p.BlockBytes = 100
	p.KeepRecent = 2
	out, err := Project(context.Background(), store, session, 0, makeReq(tool, `{"type":"message","role":"developer","content":[{"type":"input_text","text":"initial host prompt"}]},`), p)
	if err != nil {
		t.Fatal(err)
	}
	offerID := string(regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`).Find(out))
	if offerID == "" {
		t.Fatalf("expected offer ID in projection: %s", out)
	}
	cases := []struct {
		name   string
		prefix string
	}{
		{"edited developer prefix", `{"type":"message","role":"developer","content":[{"type":"input_text","text":"updated host prompt with extra runtime notice"}]},`},
		{"extra developer item", `{"role":"system","content":"outer system"},{"type":"message","role":"developer","content":[{"type":"input_text","text":"updated host prompt"}]},`},
		{"removed developer prefix", ``},
	}
	// Validate the original grant without reissuing it at the new wire position.
	for _, tc := range cases {
		if _, err := Project(context.Background(), store, session, 0, makeReq(`[]`, tc.prefix), p); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	if _, err := SubmitSummary(context.Background(), store, session, 0, p, offerID, "CANN baseline", saved); err != nil {
		t.Fatalf("instruction changes invalidated a live offer: %v", err)
	}
	for _, tc := range cases {
		projected, err := Project(context.Background(), store, session, 0, makeReq(tool, tc.prefix), p)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !bytes.Contains(projected, []byte(saved)) || bytes.Contains(projected, []byte(oldBody)) {
			t.Fatalf("%s: expected committed summary to remain projected, got %s", tc.name, projected)
		}
	}
}

func TestBranchNoteMovesWithoutInvalidatingHistory(t *testing.T) {
	store := triggerStore(t)
	ctx := context.Background()
	const session = "moving-note"
	const summary = "The confirmed findings are preserved here for the next investigation."
	const tool = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}`
	const start = `{"role":"user","content":"start"}`
	const question = `{"role":"user","content":"continue"}`
	old := strings.Repeat("evidence ", 2400)
	block := fmt.Sprintf(`{"role":"assistant","content":%q}`, old)
	tail := fmt.Sprintf(`{"role":"user","content":%q},{"role":"assistant","content":"keep"},`+question, strings.Repeat("new ", 32000))
	p := DefaultPolicy()
	p.Author, p.TokenTrigger, p.KeepRecent, p.ReplayOfferNotices = "model", true, 3, true
	p = p.WithWindow(50000, &Nudges{})
	project := func(declaration, text string, index int) []byte {
		t.Helper()
		parts := []string{start, question, block, tail}
		p.BranchNote = ""
		if index >= 0 {
			note := fmt.Sprintf(`{"role":"user","content":[{"type":"input_text","text":%q}]}`, "[Foldport branch notes]\n"+text)
			p.BranchNote = fmt.Sprintf("%d:%x", index, sha256.Sum256([]byte(note)))
			parts[index] = note + "," + parts[index]
		}
		body := fmt.Appendf(nil, `{"tools":[%s],"input":[%s]}`, declaration, strings.Join(parts, ","))
		out, err := Project(ctx, store, session, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		if index >= 0 && !bytes.Contains(out, []byte(parts[index])) {
			t.Fatal("note lost or moved in the model input")
		}
		return out
	}
	pattern := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
	issued := project(tool, "first", 1)
	id := pattern.Find(issued)
	if id == nil || !bytes.Contains(issued, []byte("items 4–4,")) {
		t.Fatal("expected the physical position of the offered block")
	}
	project("", "revised", 1)
	project("", "next turn", 3)
	if _, err := SubmitSummary(ctx, store, session, 0, p, string(id), "", summary); err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{1, 3, 0, -1} {
		out := project(tool, "updated", index)
		if bytes.Count(out, []byte(summary)) != 1 || bytes.Contains(out, []byte(old)) || pattern.Match(out) {
			t.Fatalf("note at %d changed the fold or reissued its offer", index)
		}
	}
	const note = `{"role":"user","content":[{"type":"input_text","text":"[Foldport branch notes]\nremember"}]}`
	body := fmt.Appendf(nil, `{"input":[%s,%s,%s,%s,%s,%s]}`, start, note, question, note, block, tail)
	proof := fmt.Sprintf("1:%x,3:%x", sha256.Sum256([]byte(note)), sha256.Sum256([]byte(note)))
	for _, header := range []string{proof, proof[:66], proof + ",bad", proof[67:] + "," + proof[:66], ""} {
		p.BranchNote = header
		out, err := Project(ctx, store, session, 0, body, p)
		if err != nil || bytes.Contains(out, []byte(summary)) != (header == proof) || bytes.Count(out, []byte(note)) != 2 {
			t.Fatalf("multiple notes must not hide a user copy: header=%s err=%v", header, err)
		}
	}
}
