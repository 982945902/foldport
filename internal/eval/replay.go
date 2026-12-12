package eval

import (
	"bytes"
	"context"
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
	"time"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/plugins"
	_ "github.com/mattn/go-sqlite3"
)

const ReplaySuiteName = "golden-v1"

// ReplayReport summarizes an L2 offline deterministic replay benchmark run.
type ReplayReport struct {
	Suite                  string           `json:"suite"`
	GeneratedAt            time.Time        `json:"generatedAt"`
	CommitSHA              string           `json:"commitSha,omitempty"`
	Passed                 bool             `json:"passed"`
	Score                  float64          `json:"score"`
	MeanPrefixStability    float64          `json:"meanPrefixStability"`
	MeanCompressionSavings float64          `json:"meanCompressionSavings"`
	TotalUnplannedBreaks   int              `json:"totalUnplannedBreaks"`
	ScenariosPassed        int              `json:"scenariosPassed"`
	ScenariosTotal         int              `json:"scenariosTotal"`
	DurationMs             int64            `json:"durationMs"`
	Scenarios              []ReplayScenario `json:"scenarios"`
}

// ReplayScenario records deterministic metrics & invariants for one golden trace.
type ReplayScenario struct {
	Name                   string   `json:"name"`
	Description            string   `json:"description"`
	Turns                  int      `json:"turns"`
	PrefixStability        float64  `json:"prefixStability"`
	CompressionSavings     float64  `json:"compressionSavings"`
	RawInputBytes          int      `json:"rawInputBytes,omitempty"`
	ProjectedInputBytes    int      `json:"projectedInputBytes,omitempty"`
	UnplannedPrefixBreaks  int      `json:"unplannedPrefixBreaks"`
	RestartByteIdentical   bool     `json:"restartByteIdentical"`
	OfferBudgetFlushes     int      `json:"offerBudgetFlushes,omitempty"`
	InvariantsPassed       int      `json:"invariantsPassed"`
	InvariantsTotal        int      `json:"invariantsTotal"`
	Passed                 bool     `json:"passed"`
	DurationMs             int64    `json:"durationMs"`
	Failures               []string `json:"failures,omitempty"`
	Notes                  []string `json:"notes,omitempty"`
}

// ReplayDiff compares a candidate L2 run against a saved baseline JSON.
type ReplayDiff struct {
	BaselineScore         float64  `json:"baselineScore"`
	CandidateScore        float64  `json:"candidateScore"`
	DeltaScore            float64  `json:"deltaScore"`
	DeltaPrefixStability  float64  `json:"deltaPrefixStability"`
	DeltaCompressionRatio float64  `json:"deltaCompressionRatio"`
	DeltaUnplannedBreaks  int      `json:"deltaUnplannedBreaks"`
	Regressions           []string `json:"regressions,omitempty"`
	Improvements          []string `json:"improvements,omitempty"`
}

// RunReplaySuite executes all built-in L2 golden replay scenarios against an
// in-process Foldport gateway with an echo upstream (zero model/network cost).
func RunReplaySuite(ctx context.Context, commitSHA string) (*ReplayReport, error) {
	started := time.Now()
	runners := []func(context.Context) ReplayScenario{
		scenarioPrefixStabilityAcrossOffers,
		scenarioPressureOfferNoticeBudget,
		scenarioEvalScriptTrimAndRestart,
		scenarioSubmittedSummaryBatchAndDeferral,
		scenarioBranchCompactionAndRefSearch,
	}

	report := &ReplayReport{
		Suite:          ReplaySuiteName,
		GeneratedAt:    started.UTC(),
		CommitSHA:      commitSHA,
		ScenariosTotal: len(runners),
		Scenarios:      make([]ReplayScenario, 0, len(runners)),
	}

	var sumPrefix, sumSavings float64
	var savingsCount int
	var totalInvPass, totalInv int

	for _, run := range runners {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sc := run(ctx)
		report.Scenarios = append(report.Scenarios, sc)
		if sc.Passed {
			report.ScenariosPassed++
		}
		sumPrefix += sc.PrefixStability
		if sc.RawInputBytes > 0 {
			sumSavings += sc.CompressionSavings
			savingsCount++
		}
		report.TotalUnplannedBreaks += sc.UnplannedPrefixBreaks
		totalInvPass += sc.InvariantsPassed
		totalInv += sc.InvariantsTotal
	}

	if len(report.Scenarios) > 0 {
		report.MeanPrefixStability = sumPrefix / float64(len(report.Scenarios))
	}
	if savingsCount > 0 {
		report.MeanCompressionSavings = sumSavings / float64(savingsCount)
	}

	// Score: 60% invariants pass rate + 30% prefix stability + 10% zero-unplanned-break bonus.
	invRatio := 1.0
	if totalInv > 0 {
		invRatio = float64(totalInvPass) / float64(totalInv)
	}
	breakPenalty := min(10.0, float64(report.TotalUnplannedBreaks)*3.5)
	report.Score = max(0, min(100, invRatio*60.0+report.MeanPrefixStability*30.0+(10.0-breakPenalty)))
	report.Passed = report.ScenariosPassed == report.ScenariosTotal
	report.DurationMs = time.Since(started).Milliseconds()
	return report, nil
}

// ToEvalRun converts an L2 ReplayReport into a storable eval_runs row.
func (r *ReplayReport) ToEvalRun() EvalRun {
	raw, _ := json.Marshal(r)
	status := "fail"
	if r.Passed {
		status = "pass"
	}
	return EvalRun{
		CreatedAt:  r.GeneratedAt,
		Kind:       "l2_replay",
		Suite:      r.Suite,
		CommitSHA:  r.CommitSHA,
		Status:     status,
		Passed:     r.Passed,
		Score:      r.Score,
		Summary:    fmt.Sprintf("%d/%d scenarios passed · prefix=%.1f%% · unplanned_breaks=%d · %dms", r.ScenariosPassed, r.ScenariosTotal, r.MeanPrefixStability*100, r.TotalUnplannedBreaks, r.DurationMs),
		DetailsRaw: string(raw),
	}
}

// DiffReplayReports compares baseline vs candidate L2 reports.
func DiffReplayReports(base, cand *ReplayReport) ReplayDiff {
	d := ReplayDiff{
		BaselineScore:         base.Score,
		CandidateScore:        cand.Score,
		DeltaScore:            cand.Score - base.Score,
		DeltaPrefixStability:  cand.MeanPrefixStability - base.MeanPrefixStability,
		DeltaCompressionRatio: cand.MeanCompressionSavings - base.MeanCompressionSavings,
		DeltaUnplannedBreaks:  cand.TotalUnplannedBreaks - base.TotalUnplannedBreaks,
	}
	baseByName := make(map[string]ReplayScenario, len(base.Scenarios))
	for _, s := range base.Scenarios {
		baseByName[s.Name] = s
	}
	for _, cs := range cand.Scenarios {
		bs, ok := baseByName[cs.Name]
		if !ok {
			continue
		}
		if bs.Passed && !cs.Passed {
			d.Regressions = append(d.Regressions, fmt.Sprintf("%s: PASS -> FAIL", cs.Name))
		} else if !bs.Passed && cs.Passed {
			d.Improvements = append(d.Improvements, fmt.Sprintf("%s: FAIL -> PASS", cs.Name))
		}
		if cs.UnplannedPrefixBreaks > bs.UnplannedPrefixBreaks {
			d.Regressions = append(d.Regressions, fmt.Sprintf("%s: unplanned breaks %d -> %d", cs.Name, bs.UnplannedPrefixBreaks, cs.UnplannedPrefixBreaks))
		} else if cs.UnplannedPrefixBreaks < bs.UnplannedPrefixBreaks {
			d.Improvements = append(d.Improvements, fmt.Sprintf("%s: unplanned breaks %d -> %d", cs.Name, bs.UnplannedPrefixBreaks, cs.UnplannedPrefixBreaks))
		}
		if cs.PrefixStability < bs.PrefixStability-0.02 {
			d.Regressions = append(d.Regressions, fmt.Sprintf("%s: prefix stability %.1f%% -> %.1f%%", cs.Name, bs.PrefixStability*100, cs.PrefixStability*100))
		} else if cs.PrefixStability > bs.PrefixStability+0.02 {
			d.Improvements = append(d.Improvements, fmt.Sprintf("%s: prefix stability %.1f%% -> %.1f%%", cs.Name, bs.PrefixStability*100, cs.PrefixStability*100))
		}
	}
	return d
}

// RenderReplayMarkdown formats an L2 ReplayReport for terminal or CI output.
func RenderReplayMarkdown(r *ReplayReport, diff *ReplayDiff) string {
	var b strings.Builder
	status := "PASS"
	if !r.Passed {
		status = "FAIL"
	}
	fmt.Fprintf(&b, "# Foldport L2 Deterministic Replay (%s) — %s\n\n", r.Suite, status)
	fmt.Fprintf(&b, "- **Score**: **%.1f / 100** | Scenarios: **%d/%d** | Mean Prefix Stability: **%.1f%%** | Unplanned Breaks: **%d** | Duration: **%dms**\n",
		r.Score, r.ScenariosPassed, r.ScenariosTotal, r.MeanPrefixStability*100, r.TotalUnplannedBreaks, r.DurationMs)
	if r.CommitSHA != "" {
		fmt.Fprintf(&b, "- **Commit**: `%s`\n", r.CommitSHA)
	}
	b.WriteString("\n| Scenario | Status | Turns | Prefix Stability | Input byte savings | Unplanned Breaks | Restart Identical | Invariants |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---|---:|\n")
	for _, s := range r.Scenarios {
		st := "PASS"
		if !s.Passed {
			st = "FAIL"
		}
		sav := "—"
		if s.RawInputBytes > 0 || s.CompressionSavings != 0 {
			sav = fmt.Sprintf("%.1f%%", s.CompressionSavings*100)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %d | %.1f%% | %s | %d | %v | %d/%d |\n",
			s.Name, st, s.Turns, s.PrefixStability*100, sav, s.UnplannedPrefixBreaks, s.RestartByteIdentical, s.InvariantsPassed, s.InvariantsTotal)
	}
	for _, s := range r.Scenarios {
		for _, f := range s.Failures {
			fmt.Fprintf(&b, "\n- **[FAIL] `%s`**: %s", s.Name, f)
		}
		for _, n := range s.Notes {
			fmt.Fprintf(&b, "\n- **[NOTE] `%s`**: %s", s.Name, n)
		}
	}
	if diff != nil {
		fmt.Fprintf(&b, "\n\n## Baseline Diff\n- Score: %.1f -> %.1f (%+.1f) | Prefix Stability: %+.1f%% | Unplanned Breaks: %+d\n",
			diff.BaselineScore, diff.CandidateScore, diff.DeltaScore, diff.DeltaPrefixStability*100, diff.DeltaUnplannedBreaks)
		for _, reg := range diff.Regressions {
			fmt.Fprintf(&b, "- **REGRESSION**: %s\n", reg)
		}
		for _, imp := range diff.Improvements {
			fmt.Fprintf(&b, "- **IMPROVEMENT**: %s\n", imp)
		}
	}
	b.WriteString("\n")
	return b.String()
}

// --- In-process Foldport harness ---

type replayHarness struct {
	upstream   *httptest.Server
	stateDir   string
	configPath string
	srv        *gateway.Server
}

type projectedWire struct {
	Input []json.RawMessage `json:"input"`
	Tools []json.RawMessage `json:"tools"`
}

func newReplayHarness(configTemplate string) (*replayHarness, error) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"results\":[]}"},"finish_reason":"stop"}]}`))
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	stateDir, err := os.MkdirTemp("", "foldport-l2-replay-*")
	if err != nil {
		upstream.Close()
		return nil, err
	}
	cfgPath := filepath.Join(stateDir, "config.json")
	cfgBody := fmt.Sprintf(configTemplate, upstream.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		upstream.Close()
		_ = os.RemoveAll(stateDir)
		return nil, err
	}
	srv, err := gateway.Open(cfgPath, stateDir, plugins.Registry())
	if err != nil {
		upstream.Close()
		_ = os.RemoveAll(stateDir)
		return nil, err
	}
	return &replayHarness{upstream: upstream, stateDir: stateDir, configPath: cfgPath, srv: srv}, nil
}

func (h *replayHarness) restart() error {
	if h.srv != nil {
		h.srv.Close()
	}
	srv, err := gateway.Open(h.configPath, h.stateDir, plugins.Registry())
	if err != nil {
		return err
	}
	h.srv = srv
	return nil
}

func (h *replayHarness) close() {
	if h.srv != nil {
		h.srv.Close()
	}
	if h.upstream != nil {
		h.upstream.Close()
	}
	if h.stateDir != "" {
		_ = os.RemoveAll(h.stateDir)
	}
}

func (h *replayHarness) post(path, session, boundary string, body []byte) ([]byte, int, error) {
	return h.postInGroup(path, session, boundary, "", body)
}

func (h *replayHarness) postInGroup(path, session, boundary, group string, body []byte) ([]byte, int, error) {
	req := httptest.NewRequest(http.MethodPost, "http://localhost"+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if group != "" {
		req.Header.Set("X-Foldport-Storage-Group", group)
	}
	if session != "" {
		req.Header.Set("X-Foldport-Session", session)
		req.Header.Set("X-Foldport-Omp-Tip", "l2-tip")
		req.Header.Set("X-Bili-Plugin", "omp")
		req.Header.Set("X-Bili-Plugin-Conversation", session)
		req.Header.Set("X-Bili-Host-Recovery-Owner", "omp")
	}
	if boundary != "" {
		req.Header.Set("X-Foldport-Omp-Boundary", boundary)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Body.Bytes(), rec.Code, fmt.Errorf("POST %s returned HTTP %d: %s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec.Body.Bytes(), rec.Code, nil
}

func (h *replayHarness) project(session, boundary, toolChoice string, tools []string, input []string) (projectedWire, []byte, error) {
	body := fmt.Appendf(nil, `{"biliJevHostSession":%q,"model":"l2-fixture","tools":[%s],"tool_choice":%q,"input":[%s]}`,
		session, strings.Join(tools, ","), toolChoice, strings.Join(input, ","))
	raw, _, err := h.post("/v1/responses", session, boundary, body)
	if err != nil {
		return projectedWire{}, nil, err
	}
	var w projectedWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return projectedWire{}, raw, err
	}
	return w, raw, nil
}

func (h *replayHarness) callMCP(session, toolName string, args map[string]any) (string, error) {
	return h.callMCPInGroup(session, "", toolName, args)
}

func (h *replayHarness) callMCPInGroup(session, group, toolName string, args map[string]any) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	raw, _, err := h.postInGroup("/mcp", session, "", group, payload)
	if err != nil {
		return "", err
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		return "", err
	}
	if rpc.Error != nil {
		return "", fmt.Errorf("mcp error: %s", rpc.Error.Message)
	}
	if rpc.Result.IsError {
		text := ""
		if len(rpc.Result.Content) > 0 {
			text = rpc.Result.Content[0].Text
		}
		return text, fmt.Errorf("mcp tool error: %s", text)
	}
	if len(rpc.Result.Content) == 0 {
		return "", nil
	}
	return rpc.Result.Content[0].Text, nil
}

func msgJSON(role, content string) string {
	raw, _ := json.Marshal(map[string]string{"role": role, "content": content})
	return string(raw)
}

func evalCallJSON(callID, code string) string {
	args, _ := json.Marshal(map[string]string{"language": "js", "code": code})
	raw, _ := json.Marshal(map[string]any{
		"type":      "function_call",
		"call_id":   callID,
		"name":      "eval",
		"arguments": string(args),
	})
	return string(raw)
}

func toolOutJSON(callID, output string) string {
	raw, _ := json.Marshal(map[string]any{
		"type":    "function_call_output",
		"call_id": callID,
		"output":  output,
	})
	return string(raw)
}

// itemPrefixRatio returns the byte-weighted ratio of prev's items that remain
// byte-identical at the start of cur.
func itemPrefixRatio(prev, cur []json.RawMessage) float64 {
	var totalBytes, matchedBytes int
	for _, it := range prev {
		totalBytes += len(it)
	}
	if totalBytes == 0 {
		return 1.0
	}
	limit := min(len(prev), len(cur))
	for i := 0; i < limit; i++ {
		if !bytes.Equal(prev[i], cur[i]) {
			break
		}
		matchedBytes += len(prev[i])
	}
	return float64(matchedBytes) / float64(totalBytes)
}

var reOfferID = regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`)
var reFoldRef = regexp.MustCompile(`fp_[A-Za-z0-9_-]{10,}`)

const submitToolDecl = `{"type":"function","name":"foldport_submit_summary","description":"Foldport history offers"}`
const retrieveToolDecl = `{"type":"function","name":"foldport_retrieve","description":"Retrieve archived Foldport content"}`
const evalToolDecl = `{"type":"function","name":"eval","description":"Run JS in OMP"}`

const migratedConfigTmpl = `{"upstream":%q,"default_profile":"migrated","profiles":{"migrated":{
  "plugins":[
    {"use":"responses","config":{"context_tokens":37000}},
    {"use":"archive","config":{"retention":"0s"}},
    {"use":"retrieve"},
    {"use":"history","config":{"author":"model","token_trigger":true,"keep_recent":3,"replay_offer_notices":true,"batch_apply_submitted":true}},
    {"use":"mcp"}
  ],
  "workflows":{"manual":{"nodes":[{"id":"fold","op":"history.project"}],"output":"fold"}},
  "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"manual"},"POST /mcp":{"endpoint":"mcp"}}
}}}`

const evalTrimConfigTmpl = `{"default_provider":"test","default_profile":"jev",
  "default_storage_group":"default","storage_groups":["default","isolated"],
  "providers":{"test":{"base_url":%q,"endpoints":{"relay":{"auth":"passthrough"},"chat":{"path":"/v1/chat/completions","auth":"none"}}}},
  "models":{"trim":{"provider":"test","endpoint":"chat","model":"group/foldport-summary"}},
  "profiles":{"jev":{
    "plugins":[
      {"use":"responses","config":{"context_tokens":120000}},
      {"use":"archive","config":{"retention":"0s"}},
      {"use":"retrieve"},
      {"use":"search"},
      {"use":"mcp"},
      {"use":"tool_output_trim","config":{"model_ref":"trim"}},
      {"use":"jev"}
    ],
    "routes":{"POST /v1/responses":{"endpoint":"responses","workflow":"jev.first_view"},"POST /mcp":{"endpoint":"mcp"}}
}}}`

// --- Scenario 1: Multi-turn prefix stability across offer issuance & restart ---
func scenarioPrefixStabilityAcrossOffers(_ context.Context) ReplayScenario {
	start := time.Now()
	sc := ReplayScenario{
		Name:        "prefix_stability_across_offers",
		Description: "验证常规 offer 发放、静默续跑与代理重启前后出站 input 逐字节前缀稳定",
	}
	check := func(ok bool, msg string) {
		sc.InvariantsTotal++
		if ok {
			sc.InvariantsPassed++
		} else {
			sc.Failures = append(sc.Failures, msg)
		}
	}

	h, err := newReplayHarness(migratedConfigTmpl)
	if err != nil {
		check(false, "harness init: "+err.Error())
		sc.DurationMs = time.Since(start).Milliseconds()
		return sc
	}
	defer h.close()

	const sess = "l2-prefix-offers"
	tools := []string{submitToolDecl}
	input := []string{
		msgJSON("user", "start debugging"),
		msgJSON("assistant", strings.Repeat("older evidence ", 1650)),
	}
	w0, _, err := h.project(sess, "b0", "auto", tools, input)
	check(err == nil && len(w0.Input) == len(input), "warmup turn should not inject offers")
	sc.Turns++

	input = append(input,
		msgJSON("user", "second step"),
		msgJSON("assistant", strings.Repeat("second evidence ", 420)),
		msgJSON("user", strings.Repeat("recent instructions ", 4500)),
		msgJSON("assistant", "working"),
		msgJSON("user", "continue"),
	)
	w1, _, err := h.project(sess, "b0", "auto", tools, input)
	sc.Turns++
	r1 := itemPrefixRatio(w0.Input, w1.Input)
	check(err == nil && r1 == 1.0 && len(w1.Input) == len(input)+1, "first offer must append without mutating prior prefix")

	input = append(input, msgJSON("assistant", "reply 2"), msgJSON("user", "next"))
	w2, rawBeforeRestart, err := h.project(sess, "b0", "none", tools, input)
	sc.Turns++
	r2 := itemPrefixRatio(w1.Input, w2.Input)
	check(err == nil && r2 == 1.0, "quiet continuation turn must preserve offer notice prefix")

	err = h.restart()
	check(err == nil, "gateway restart failed")
	w3, rawAfterRestart, err := h.project(sess, "b0", "none", tools, input)
	sc.Turns++
	r3 := itemPrefixRatio(w2.Input, w3.Input)
	sc.RestartByteIdentical = err == nil && bytes.Equal(rawBeforeRestart, rawAfterRestart)
	check(sc.RestartByteIdentical, "post-restart projection must be byte-identical")

	ratios := []float64{r1, r2, r3}
	sum := 0.0
	for _, r := range ratios {
		sum += r
		if r < 0.999 {
			sc.UnplannedPrefixBreaks++
		}
	}
	sc.PrefixStability = sum / float64(len(ratios))
	sc.Passed = len(sc.Failures) == 0
	sc.DurationMs = time.Since(start).Milliseconds()
	return sc
}

// --- Scenario 2: High-pressure (>=75% window) offer notice throttle & budget prefix preservation ---
func scenarioPressureOfferNoticeBudget(_ context.Context) ReplayScenario {
	start := time.Now()
	sc := ReplayScenario{
		Name:        "pressure_offer_notice_budget",
		Description: "验证高压(>=75%窗口)首次发 offer、后续短轮次不重复发放，以及 24KiB 临界/超预算旧记录的前缀保留",
	}
	check := func(ok bool, msg string) {
		sc.InvariantsTotal++
		if ok {
			sc.InvariantsPassed++
		} else {
			sc.Failures = append(sc.Failures, msg)
		}
	}

	h, err := newReplayHarness(migratedConfigTmpl)
	if err != nil {
		check(false, "harness init: "+err.Error())
		sc.DurationMs = time.Since(start).Milliseconds()
		return sc
	}
	defer h.close()

	const sess = "l2-pressure-budget"
	tools := []string{submitToolDecl}
	// Build a high-pressure history (>80% of 37,000 tokens ≈ >125KB) with many foldable spans.
	var input []string
	for i := 0; i < 24; i++ {
		input = append(input,
			msgJSON("user", fmt.Sprintf("pressure task %d: investigate build log", i)),
			msgJSON("assistant", fmt.Sprintf("analysis %d: %s", i, strings.Repeat("build output evidence line ", 220))),
		)
	}
	input = append(input, msgJSON("user", "keep recent context active"), msgJSON("assistant", "ok"))

	// 1. First request under pressure must issue an offer notice.
	first, _, err := h.project(sess, "b0", "auto", tools, input)
	sc.Turns++
	firstIssued := err == nil && len(first.Input) == len(input)+1 && reOfferID.Match(first.Input[len(input)])
	check(firstIssued, "first request under pressure must issue an offer notice")

	// 2. Subsequent 12 short pressure rounds must preserve 100% prefix and NOT reissue offers.
	prev := first
	var ratios []float64
	reissuedRounds := 0
	for round := 0; round < 12; round++ {
		input = append(input,
			msgJSON("user", fmt.Sprintf("continue pressure round %d", round)),
			msgJSON("assistant", fmt.Sprintf("step %d complete", round)),
		)
		cur, _, err := h.project(sess, "b0", "auto", tools, input)
		sc.Turns++
		if err != nil {
			check(false, fmt.Sprintf("round %d failed: %v", round, err))
			break
		}
		r := itemPrefixRatio(prev.Input, cur.Input)
		ratios = append(ratios, r)
		if r < 0.999 {
			sc.UnplannedPrefixBreaks++
			if len(cur.Input) < len(prev.Input) {
				sc.OfferBudgetFlushes++
			}
		}
		if len(cur.Input) != len(input)+1 {
			reissuedRounds++
		}
		prev = cur
	}
	check(reissuedRounds == 0, fmt.Sprintf("subsequent short pressure rounds must not reissue offers (reissued on %d/12 rounds)", reissuedRounds))

	// 3. Budget-boundary (24KiB-100) and over-budget legacy (24KiB+100) journals must keep prefix intact across restart.
	archivePath := filepath.Join(h.stateDir, "groups", "default", "archive.sqlite") + "?_busy_timeout=5000"
	archiveDB, dbErr := sql.Open("sqlite3", archivePath)
	check(dbErr == nil, fmt.Sprintf("open archive db for budget check: %v", dbErr))
	if dbErr == nil {
		defer archiveDB.Close()
		var raw []byte
		scanErr := archiveDB.QueryRow(`SELECT body FROM history_offer_notices WHERE session=?`, sess).Scan(&raw)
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
		}
		validJournal := scanErr == nil && json.Unmarshal(raw, &journal) == nil && len(journal.Notices) >= 1
		check(validJournal, fmt.Sprintf("expected persisted pressure offer notice journal: %v", scanErr))

		if validJournal {
			const budget = offerNoticeBudgetBytes
			err = h.restart()
			check(err == nil, "restart before budget boundary check failed")
			for _, targetSize := range []int{budget - 100, budget + 100} {
				if len(raw) < targetSize {
					journal.Notices[0].Message.Content += strings.Repeat("x", targetSize-len(raw))
					var mErr error
					raw, mErr = json.Marshal(journal)
					check(mErr == nil && len(raw) == targetSize, fmt.Sprintf("pad notice journal to %d bytes (got %d, err=%v)", targetSize, len(raw), mErr))
				}
				_, execErr := archiveDB.Exec(`UPDATE history_offer_notices SET body=? WHERE session=?`, raw, sess)
				check(execErr == nil, fmt.Sprintf("update %d-byte notice journal: %v", targetSize, execErr))

				preserved, _, pErr := h.project(sess, "b0", "none", tools, input)
				sc.Turns++
				input = append(input, msgJSON("user", fmt.Sprintf("next high-pressure turn at %d bytes", targetSize)))
				cur, _, cErr := h.project(sess, "b0", "auto", tools, input)
				sc.Turns++

				r := itemPrefixRatio(preserved.Input, cur.Input)
				ratios = append(ratios, r)
				if r < 0.999 {
					sc.UnplannedPrefixBreaks++
					sc.OfferBudgetFlushes++
				}
				check(pErr == nil && cErr == nil && r == 1.0 && len(cur.Input) == len(input)+1,
					fmt.Sprintf("%d-byte notice journal must preserve prefix without wiping or reissuing (ratio=%.4f len=%d want=%d)", targetSize, r, len(cur.Input), len(input)+1))
				prev = cur
			}
		}
	}

	// 4. Restart determinism on final state.
	err = h.restart()
	check(err == nil, "final restart failed")
	afterRestart, _, err := h.project(sess, "b0", "none", tools, input)
	sc.Turns++
	sc.RestartByteIdentical = err == nil && itemPrefixRatio(prev.Input, afterRestart.Input) == 1.0
	check(sc.RestartByteIdentical, "post-restart prefix must match last pressure turn")

	// 5. New compaction boundary allows a fresh notice.
	compacted, _, cErr := h.project(sess, "b1-compacted", "auto", tools, input)
	sc.Turns++
	check(cErr == nil && len(compacted.Input) == len(input)+1 && reOfferID.Match(compacted.Input[len(input)]),
		"new compaction boundary must allow a fresh offer notice")

	if len(ratios) > 0 {
		sum := 0.0
		for _, r := range ratios {
			sum += r
		}
		sc.PrefixStability = sum / float64(len(ratios))
	}
	sc.Passed = len(sc.Failures) == 0
	sc.DurationMs = time.Since(start).Milliseconds()
	return sc
}

// --- Scenario 3: OMP eval script trimming (eval2) + empty output + restart ---
func scenarioEvalScriptTrimAndRestart(_ context.Context) ReplayScenario {
	start := time.Now()
	sc := ReplayScenario{
		Name:        "eval_script_trim_and_restart",
		Description: "验证 >1024B/空输出 OMP eval 脚本裁剪净省、小脚本保留与重启后字节级一致重放",
	}
	check := func(ok bool, msg string) {
		sc.InvariantsTotal++
		if ok {
			sc.InvariantsPassed++
		} else {
			sc.Failures = append(sc.Failures, msg)
		}
	}

	h, err := newReplayHarness(evalTrimConfigTmpl)
	if err != nil {
		check(false, "harness init: "+err.Error())
		sc.DurationMs = time.Since(start).Milliseconds()
		return sc
	}
	defer h.close()

	const sess = "l2-eval-trim"
	tools := []string{evalToolDecl, retrieveToolDecl}
	largeScript := "const cfg = { mode: 'audit' };\n" + strings.Repeat("// audit step verification line\n", 80) + "console.log('done');\n"
	smallScript := "console.log('small');"

	// Turn 1: user prompt followed by parallel completed tool batch (large empty-output eval + small eval)
	input := []string{
		msgJSON("user", "run diagnostic scripts"),
		evalCallJSON("call_large_empty", largeScript),
		evalCallJSON("call_small", smallScript),
		toolOutJSON("call_large_empty", ""),
		toolOutJSON("call_small", "small"),
	}
	rawInboundBytes := 0
	for _, s := range input {
		rawInboundBytes += len(s)
	}

	w1, raw1, err := h.project(sess, "b0", "auto", tools, input)
	sc.Turns++
	check(err == nil, "turn 1 projection failed")
	check(len(w1.Input) == len(input), "eval trim must preserve item count")
	// Large script (index 1) should be replaced by archive pointer, small script (index 2) preserved verbatim
	check(strings.Contains(string(w1.Input[1]), "fp_") && len(w1.Input[1]) < len(input[1])/2, "large empty-output eval script should be trimmed to pointer")
	check(strings.Contains(string(w1.Input[2]), "console.log('small')"), "small eval script (<1024B) must stay intact")

	outboundInputBytes := 0
	for _, it := range w1.Input {
		outboundInputBytes += len(it)
	}
	if err == nil && rawInboundBytes > 0 && outboundInputBytes > 0 {
		sc.RawInputBytes, sc.ProjectedInputBytes = rawInboundBytes, outboundInputBytes
		sc.CompressionSavings = float64(rawInboundBytes-outboundInputBytes) / float64(rawInboundBytes)
	}

	// Turn 2: continuation preserves trimmed prefix byte-for-byte
	input2 := append(input, msgJSON("assistant", "proceeding"), msgJSON("user", "verify"))
	w2, raw2, err := h.project(sess, "b0", "auto", tools, input2)
	sc.Turns++
	r2 := itemPrefixRatio(w1.Input, w2.Input)
	check(err == nil && r2 == 1.0, "continuation turn must preserve trimmed eval prefix")

	// Restart & replay must be byte-identical
	err = h.restart()
	check(err == nil, "restart failed")
	w3, raw3, err := h.project(sess, "b0", "auto", tools, input2)
	sc.Turns++
	r3 := itemPrefixRatio(w2.Input, w3.Input)
	sc.RestartByteIdentical = err == nil && bytes.Equal(raw2, raw3) && len(raw1) > 0
	check(sc.RestartByteIdentical, "post-restart eval trim replay must be byte-identical")

	sc.PrefixStability = (r2 + r3) / 2.0
	if r2 < 0.999 {
		sc.UnplannedPrefixBreaks++
	}
	if r3 < 0.999 {
		sc.UnplannedPrefixBreaks++
	}
	sc.Passed = len(sc.Failures) == 0
	sc.DurationMs = time.Since(start).Milliseconds()
	return sc
}

// --- Scenario 4: Submitted summary deferral (<4096 tok) & batch application ---
func scenarioSubmittedSummaryBatchAndDeferral(_ context.Context) ReplayScenario {
	start := time.Now()
	sc := ReplayScenario{
		Name:        "submitted_summary_batch_and_deferral",
		Description: "验证小额提交摘要延迟生效(不拆缓存)、达标后批量生效压缩收益及生效后稳定续跑",
	}
	check := func(ok bool, msg string) {
		sc.InvariantsTotal++
		if ok {
			sc.InvariantsPassed++
		} else {
			sc.Failures = append(sc.Failures, msg)
		}
	}

	h, err := newReplayHarness(migratedConfigTmpl)
	if err != nil {
		check(false, "harness init: "+err.Error())
		sc.DurationMs = time.Since(start).Milliseconds()
		return sc
	}
	defer h.close()

	const sess = "l2-batch-submit"
	tools := []string{submitToolDecl}
	input := []string{
		msgJSON("user", "investigate issue A"),
		msgJSON("assistant", strings.Repeat("detailed log evidence alpha ", 1600)),
		msgJSON("user", "investigate issue B"),
		msgJSON("assistant", strings.Repeat("detailed log evidence beta ", 1600)),
		msgJSON("user", strings.Repeat("active recent work context ", 1800)),
		msgJSON("assistant", "working on final fix"),
		msgJSON("user", "check status"),
	}

	w1, _, err := h.project(sess, "b0", "auto", tools, input)
	sc.Turns++
	check(err == nil, "initial offer turn failed")
	offerNotice := string(w1.Input[len(w1.Input)-1])
	offerIDs := reOfferID.FindAllString(offerNotice, -1)
	check(len(offerIDs) >= 1, fmt.Sprintf("expected at least 1 offer ID, got %d", len(offerIDs)))

	if len(offerIDs) >= 1 {
		// Submit summaries for all offered spans via MCP
		summaries := make([]map[string]string, 0, len(offerIDs))
		for i, id := range offerIDs {
			summaries = append(summaries, map[string]string{
				"offer_id": id,
				"topic":    fmt.Sprintf("Investigation %d", i+1),
				"summary":  fmt.Sprintf("Root cause %d isolated in build pipeline; artifacts verified and next fix staged.", i+1),
			})
		}
		resText, mcpErr := h.callMCP(sess, "foldport_submit_summary", map[string]any{"summaries": summaries})
		check(mcpErr == nil && strings.Contains(resText, "fp_"), fmt.Sprintf("MCP foldport_submit_summary failed: %v %s", mcpErr, resText))
	}

	// Next user turn boundary should apply the batch (since >= 4096 tokens / >= 10% savings)
	inputAfter := append(input, msgJSON("assistant", "summary submitted"), msgJSON("user", "new user turn after submit"))
	rawBefore := 0
	for _, s := range inputAfter {
		rawBefore += len(s)
	}
	wApplied, _, err := h.project(sess, "b0", "none", tools, inputAfter)
	sc.Turns++
	check(err == nil, "post-submit turn failed")

	appliedBytes := 0
	for _, it := range wApplied.Input {
		appliedBytes += len(it)
	}
	if err == nil && rawBefore > 0 && appliedBytes > 0 {
		sc.RawInputBytes, sc.ProjectedInputBytes = rawBefore, appliedBytes
		sc.CompressionSavings = float64(rawBefore-appliedBytes) / float64(rawBefore)
	}
	check(sc.CompressionSavings >= 0.15, fmt.Sprintf("expected >=15%% compression savings after batch apply, got %.1f%%", sc.CompressionSavings*100))

	// Post-apply continuation must keep 100% prefix stability
	inputNext := append(inputAfter, msgJSON("assistant", "continuing after fold"), msgJSON("user", "follow-up"))
	wNext, rawNext, err := h.project(sess, "b0", "none", tools, inputNext)
	sc.Turns++
	rPost := itemPrefixRatio(wApplied.Input, wNext.Input)
	check(err == nil && rPost == 1.0, "post-apply continuation must preserve folded prefix")

	err = h.restart()
	check(err == nil, "restart failed")
	wRestart, rawRestart, err := h.project(sess, "b0", "none", tools, inputNext)
	sc.Turns++
	rRestart := itemPrefixRatio(wNext.Input, wRestart.Input)
	sc.RestartByteIdentical = err == nil && bytes.Equal(rawNext, rawRestart)
	check(sc.RestartByteIdentical, "post-restart folded replay must be byte-identical")

	sc.PrefixStability = (rPost + rRestart) / 2.0
	if rPost < 0.999 {
		sc.UnplannedPrefixBreaks++
	}
	if rRestart < 0.999 {
		sc.UnplannedPrefixBreaks++
	}
	sc.Passed = len(sc.Failures) == 0
	sc.DurationMs = time.Since(start).Milliseconds()
	return sc
}

// --- Scenario 5: Branch/compaction isolation + in-ref foldport_search ---
func scenarioBranchCompactionAndRefSearch(_ context.Context) ReplayScenario {
	start := time.Now()
	sc := ReplayScenario{
		Name:        "branch_compaction_and_ref_search",
		Description: "验证分支/压缩边界严格隔离，以及归档 eval 指针通过 MCP foldport_search(ref=...) 精确命中偏移",
	}
	check := func(ok bool, msg string) {
		sc.InvariantsTotal++
		if ok {
			sc.InvariantsPassed++
		} else {
			sc.Failures = append(sc.Failures, msg)
		}
	}

	h, err := newReplayHarness(evalTrimConfigTmpl)
	if err != nil {
		check(false, "harness init: "+err.Error())
		sc.DurationMs = time.Since(start).Milliseconds()
		return sc
	}
	defer h.close()

	const sess = "l2-branch-refsearch"
	tools := []string{evalToolDecl, retrieveToolDecl}
	needle := "UNIQUE_CANARY_TOKEN_98765"
	script := strings.Repeat("// padding line for eval archive\n", 45) + "const canary = '" + needle + "';\n"
	input := []string{
		msgJSON("user", "inspect canary"),
		evalCallJSON("call_canary", script),
		toolOutJSON("call_canary", "ok"),
	}
	w1, raw1, err := h.project(sess, "b0", "auto", tools, input)
	sc.Turns++
	check(err == nil, "projection failed")
	if err != nil || len(w1.Input) < 2 {
		check(false, "projection did not preserve the tool call")
		sc.DurationMs = time.Since(start).Milliseconds()
		return sc
	}
	ref := reFoldRef.FindString(string(w1.Input[1]))
	check(ref != "", "expected archived fp_ ref on trimmed eval call")

	if ref != "" {
		res, mcpErr := h.callMCP(sess, "foldport_search", map[string]any{
			"query": needle,
			"ref":   ref,
		})
		check(mcpErr == nil && strings.Contains(res, needle) && strings.Contains(res, "offset"), fmt.Sprintf("in-ref search failed: %v %s", mcpErr, res))

		// Different session must NOT be able to search this ref (session isolation)
		_, isoErr := h.callMCP("other-isolated-session", "foldport_search", map[string]any{
			"query": needle,
			"ref":   ref,
		})
		check(isoErr != nil, "cross-session foldport_search(ref=...) must be rejected")
		_, isoErr = h.callMCPInGroup("other-isolated-group", "isolated", "foldport_retrieve", map[string]any{"ref": ref})
		check(isoErr != nil, "archive ref must not resolve from another storage group")
	}

	err = h.restart()
	check(err == nil, "restart failed")
	w2, raw2, err := h.project(sess, "b0", "auto", tools, input)
	sc.Turns++
	rRestart := itemPrefixRatio(w1.Input, w2.Input)
	sc.RestartByteIdentical = err == nil && bytes.Equal(raw1, raw2)
	check(sc.RestartByteIdentical, "post-restart projection must be byte-identical")
	if ref != "" {
		var source strings.Builder
		for offset := 0; offset < len(script); {
			text, err := h.callMCP(sess, "foldport_retrieve", map[string]any{"ref": ref, "offset": offset, "max_bytes": 512})
			var page archive.Page
			if err != nil || json.Unmarshal([]byte(text), &page) != nil || page.Offset != offset || len(page.Text) == 0 || page.Total != len(script) {
				break
			}
			source.WriteString(page.Text)
			if page.Next != offset+len(page.Text) {
				break
			}
			offset = page.Next
		}
		check(source.String() == script, "archive ref must recover the exact source after restart")
	}

	sc.PrefixStability = rRestart
	if rRestart < 0.999 {
		sc.UnplannedPrefixBreaks++
	}
	sc.Passed = len(sc.Failures) == 0
	sc.DurationMs = time.Since(start).Milliseconds()
	return sc
}
