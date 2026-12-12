package eval

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
)

const PairedSuite = "foldport-paired-v1"

var pairedArms = [...]string{"omp_only", "current", "candidate"}
var pairedScenarios = [...]string{"daily-fold", "immediate-recall", "omp-compact"}

// PairedTokens keeps reported zero distinct from missing provider counters.
type PairedTokens struct {
	UncachedInput *int64 `json:"uncached_input"`
	CacheRead     *int64 `json:"cache_read"`
	CacheWrite    *int64 `json:"cache_write"`
	Output        *int64 `json:"output"`
}

// PairedRate gives USD per million tokens for an exact provider and served model.
type PairedRate struct {
	UncachedInput *float64 `json:"uncached_input"`
	CacheRead     *float64 `json:"cache_read"`
	CacheWrite    *float64 `json:"cache_write"`
	Output        *float64 `json:"output"`
}

type PairedPrices map[string]map[string]PairedRate

type PairedReport struct {
	Suite          string            `json:"suite"`
	GeneratedAt    time.Time         `json:"generatedAt"`
	CommitSHA      string            `json:"commitSha,omitempty"`
	TrajectoryMode string            `json:"trajectoryMode"`
	Provider       string            `json:"provider,omitempty"`
	Model          string            `json:"model,omitempty"`
	Status         string            `json:"status"`
	ReplayStatus   string            `json:"replayStatus"`
	FidelityStatus string            `json:"fidelityStatus"`
	Compression    PairedCompression `json:"compression"`
	ReplayFailures []string          `json:"replayFailures,omitempty"`
	Summary        string            `json:"summary"`
	Pairs          []PairedCase      `json:"pairs"`
	CompletePairs  int               `json:"completePairs"`
	PricedPairs    int               `json:"pricedPairs"`
	FailedRequests int               `json:"failedRequests"`
	Latency        []PairedLatency   `json:"latency"`
}

type PairedLatency struct {
	Scenario string   `json:"scenario"`
	Arm      string   `json:"arm"`
	Phase    string   `json:"phase"`
	Samples  int      `json:"samples"`
	MedianMS *float64 `json:"medianMs,omitempty"`
	P95MS    *float64 `json:"p95Ms,omitempty"`
}

type PairedCompression struct {
	Status        string        `json:"status"`
	MeasuredPairs int           `json:"measuredPairs"`
	DirectHits    int           `json:"candidateDirectHits"`
	RecalledHits  int           `json:"candidateRecalledHits"`
	Misses        int           `json:"candidateMisses"`
	VsOMP         *InputSavings `json:"candidateVsOmpInput,omitempty"`
	VsCurrent     *InputSavings `json:"candidateVsCurrentInput,omitempty"`
}

// InputSavings includes auxiliary and recall prompts. Positive savings mean
// fewer input tokens, independent of cache discounts and output cost.
type InputSavings struct {
	BaselineTokens  int64   `json:"baselineTokens"`
	CandidateTokens int64   `json:"candidateTokens"`
	NetSavedTokens  int64   `json:"netSavedTokens"`
	SavedFraction   float64 `json:"savedFraction"`
}

func inputSavings(base, candidate int64) *InputSavings {
	return &InputSavings{base, candidate, base - candidate, float64(base-candidate) / float64(base)}
}

type PairedCase struct {
	ID                 int           `json:"id"`
	Scenario           string        `json:"scenario"`
	Status             string        `json:"status"`
	Arms               []PairedArm   `json:"arms"`
	VsOMPInput         *InputSavings `json:"candidateVsOmpInput,omitempty"`
	VsCurrentInput     *InputSavings `json:"candidateVsCurrentInput,omitempty"`
	VsOMPUSD           *float64      `json:"candidateVsOmpUsd,omitempty"`
	VsCurrentUSD       *float64      `json:"candidateVsCurrentUsd,omitempty"`
	VsOMPElapsedMS     *float64      `json:"candidateVsOmpElapsedMs,omitempty"`
	VsCurrentElapsedMS *float64      `json:"candidateVsCurrentElapsedMs,omitempty"`
}

type PairedArm struct {
	Arm               string       `json:"arm"`
	Outcome           string       `json:"outcome"`
	Reason            string       `json:"reason,omitempty"`
	ElapsedMS         *float64     `json:"elapsedMs,omitempty"`
	LookupRounds      int          `json:"lookupRounds"`
	GatewayOverheadMS *float64     `json:"gatewayOverheadMs,omitempty"`
	Requests          int          `json:"requests"`
	LookupCalls       int          `json:"lookupCalls"`
	BillableRequests  int          `json:"billableRequests"`
	FailedRequests    int          `json:"failedRequests"`
	Tokens            PairedTokens `json:"tokens"`
	InputTokens       *int64       `json:"inputTokens,omitempty"`
	CostUSD           *float64     `json:"costUsd,omitempty"`
	TTFTSamples       int          `json:"ttftSamples"`
	TTFTMedianMS      *float64     `json:"ttftMedianMs,omitempty"`
	TTFTP95MS         *float64     `json:"ttftP95Ms,omitempty"`
	firstTTFT         []float64
	followupTTFT      []float64
}

type pairedEvent struct {
	Event          string       `json:"event"`
	PairID         int          `json:"pair_id"`
	Scenario       string       `json:"scenario"`
	Arm            string       `json:"arm"`
	Outcome        string       `json:"outcome"`
	Reason         string       `json:"reason"`
	ElapsedMS      *float64     `json:"elapsed_ms"`
	ResponseStatus string       `json:"response_status"`
	TransportError bool         `json:"transport_error"`
	DownstreamErr  bool         `json:"downstream_error"`
	Lookups        int          `json:"lookup_rounds"`
	OverheadMS     *float64     `json:"gateway_overhead_ms"`
	Operation      string       `json:"operation"`
	Status         int          `json:"status"`
	Issue          string       `json:"issue"`
	Provider       string       `json:"provider"`
	Model          string       `json:"model"`
	RouteModel     string       `json:"route_model"`
	TTFT           *float64     `json:"ttft_ms"`
	Tokens         PairedTokens `json:"tokens"`
	InputTotal     *int64       `json:"input_total,omitempty"` // inclusive, independent of cache category visibility
	Scenarios      []string     `json:"scenarios"`
	PairsPer       int          `json:"pairs_per_scenario"`
}

type pairedKey struct {
	scenario string
	pair     int
}

type armLedger struct {
	terminal *pairedEvent
	requests []pairedEvent
}

// ParsePairedLedger validates coverage before issuing a verdict. Only a complete
// experiment can pass. A witnessed probe miss is never hidden by missing data.
func ParsePairedLedger(raw io.Reader, prices PairedPrices, replay *ReplayReport, commit string) (*PairedReport, error) {
	if err := prices.Validate(); err != nil {
		return nil, err
	}
	rows := make(map[pairedKey]map[string]*armLedger)
	var end *pairedEvent
	scan := bufio.NewScanner(raw)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for line := 1; scan.Scan(); line++ {
		var e pairedEvent
		if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("invalid paired ledger line %d: %w", line, err)
		}
		if end != nil {
			return nil, fmt.Errorf("paired ledger line %d follows suite_end", line)
		}
		if e.Event == "suite_end" {
			end = &e
			continue
		}
		if !slices.Contains(pairedScenarios[:], e.Scenario) || e.PairID < 1 || !slices.Contains(pairedArms[:], e.Arm) {
			return nil, fmt.Errorf("paired ledger line %d has invalid scope", line)
		}
		key := pairedKey{e.Scenario, e.PairID}
		if rows[key] == nil {
			rows[key] = make(map[string]*armLedger, len(pairedArms))
		}
		arm := rows[key][e.Arm]
		if arm == nil {
			arm = new(armLedger)
			rows[key][e.Arm] = arm
		}
		switch e.Event {
		case "arm":
			if arm.terminal != nil || e.Lookups < 0 || !validMeasurement(e.ElapsedMS) || !validMeasurement(e.OverheadMS) ||
				!slices.Contains([]string{"direct_hit", "recalled_hit", "miss", "invalid"}, e.Outcome) ||
				e.Outcome == "recalled_hit" && e.Lookups == 0 {
				return nil, fmt.Errorf("paired ledger line %d has invalid arm outcome", line)
			}
			arm.terminal = &e
		case "request":
			if e.Operation == "" || e.Status < 0 || e.Status > 599 || !validMeasurement(e.ElapsedMS) || !validMeasurement(e.TTFT) || !validTokens(e.Tokens) || !e.validInputTotal() {
				return nil, fmt.Errorf("paired ledger line %d has invalid request metrics", line)
			}
			arm.requests = append(arm.requests, e)
		default:
			return nil, fmt.Errorf("paired ledger line %d has unexpected event %q", line, e.Event)
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if end == nil || len(end.Scenarios) == 0 || end.PairsPer < 1 || end.PairsPer > 1000 || end.Provider == "" || end.Model == "" {
		return nil, errors.New("paired ledger lacks a valid suite_end")
	}
	for index, scenario := range end.Scenarios {
		if !slices.Contains(pairedScenarios[:], scenario) || slices.Contains(end.Scenarios[:index], scenario) {
			return nil, fmt.Errorf("invalid or repeated scenario %q in suite_end", scenario)
		}
	}
	for key := range rows {
		if !slices.Contains(end.Scenarios, key.scenario) || key.pair > end.PairsPer {
			return nil, fmt.Errorf("unlisted paired ledger scope %s/%d", key.scenario, key.pair)
		}
	}

	report := &PairedReport{Suite: PairedSuite, GeneratedAt: time.Now().UTC(), CommitSHA: commit, TrajectoryMode: "synthetic_fixed_trajectory", Status: "pass", ReplayStatus: "insufficient_data"}
	if replay != nil {
		report.ReplayStatus = "pass"
		if !replay.Passed {
			report.ReplayStatus = "fail"
			for _, scenario := range replay.Scenarios {
				for _, failure := range scenario.Failures {
					report.ReplayFailures = append(report.ReplayFailures, scenario.Name+": "+failure)
				}
			}
		}
	}
	report.Provider, report.Model = end.Provider, end.Model
	c := &report.Compression
	var inputs [3]int64
	for _, scenario := range end.Scenarios {
		var phaseSamples [3][2][]float64
		for pair := 1; pair <= end.PairsPer; pair++ {
			key := pairedKey{scenario, pair}
			item := summarizePair(key, rows[key], prices, end.Provider, end.Model)
			report.Pairs = append(report.Pairs, item)
			switch item.Arms[2].Outcome {
			case "direct_hit":
				c.DirectHits++
			case "recalled_hit":
				c.RecalledHits++
			case "miss":
				c.Misses++
			}
			if item.VsOMPInput != nil && item.VsCurrentInput != nil {
				c.MeasuredPairs++
				for i, arm := range item.Arms {
					inputs[i] += *arm.InputTokens
				}
			}
			for _, arm := range item.Arms {
				report.FailedRequests += arm.FailedRequests
			}
			if item.Arms[0].Outcome != "invalid" && item.Arms[1].Outcome != "invalid" && item.Arms[2].Outcome != "invalid" {
				report.CompletePairs++
				for index, arm := range item.Arms {
					phaseSamples[index][0] = append(phaseSamples[index][0], arm.firstTTFT...)
					phaseSamples[index][1] = append(phaseSamples[index][1], arm.followupTTFT...)
				}
			}
			if item.VsOMPUSD != nil && item.VsCurrentUSD != nil {
				report.PricedPairs++
			}
			if item.Status == "fail" || item.Status == "insufficient_data" && report.Status == "pass" {
				report.Status = item.Status
			}
		}
		for index, arm := range pairedArms {
			for phase, values := range phaseSamples[index] {
				median, p95 := summarizeTTFT(values)
				report.Latency = append(report.Latency, PairedLatency{Scenario: scenario, Arm: arm,
					Phase: [...]string{"first", "followup"}[phase], Samples: len(values), MedianMS: median, P95MS: p95})
			}
		}
	}
	report.FidelityStatus = report.Status
	if report.ReplayStatus == "fail" {
		report.Status = "fail"
	} else if report.ReplayStatus != "pass" && report.Status == "pass" {
		report.Status = "insufficient_data"
	}
	// Status remains the quality gate. Never claim a reduction from a subset
	// of the declared experiment or average percentages across unequal prompts.
	c.Status = "insufficient_data"
	if report.Status == "fail" {
		c.Status = "fail"
	} else if report.Status == "pass" && c.MeasuredPairs == len(report.Pairs) {
		c.VsOMP = inputSavings(inputs[0], inputs[2])
		c.VsCurrent = inputSavings(inputs[1], inputs[2])
		c.Status = "no_savings"
		if inputs[2] < inputs[0] && inputs[2] < inputs[1] {
			c.Status = "pass"
		}
	}
	report.Summary = fmt.Sprintf("net input %s (%d/%d measured)", c.Status, c.MeasuredPairs, len(report.Pairs))
	if c.VsOMP != nil {
		report.Summary += fmt.Sprintf(" · tokens saved vs OMP %+d (%+.1f%%), vs current %+d (%+.1f%%)",
			c.VsOMP.NetSavedTokens, c.VsOMP.SavedFraction*100, c.VsCurrent.NetSavedTokens, c.VsCurrent.SavedFraction*100)
	}
	report.Summary += fmt.Sprintf(" · L2 %s · task fidelity %s (%d direct, %d recalled, %d missed) · %d/%d complete pairs · %d priced", report.ReplayStatus, report.FidelityStatus, c.DirectHits, c.RecalledHits, c.Misses, report.CompletePairs, len(report.Pairs), report.PricedPairs)
	if report.FailedRequests != 0 {
		report.Summary += fmt.Sprintf(" · %d failed requests", report.FailedRequests)
	}
	return report, nil
}

func validMeasurement(value *float64) bool {
	return value == nil || *value >= 0 && !math.IsNaN(*value) && !math.IsInf(*value, 0)
}

func (e pairedEvent) validInputTotal() bool {
	if e.InputTotal == nil {
		return true
	}
	if *e.InputTotal < 0 || *e.InputTotal > 1<<40 {
		return false
	}
	known, complete := e.inputVolume()
	return known <= *e.InputTotal && (!complete || known == *e.InputTotal)
}

func (e pairedEvent) inputVolume() (int64, bool) {
	var sum int64
	complete := true
	for _, n := range [...]*int64{e.Tokens.UncachedInput, e.Tokens.CacheRead, e.Tokens.CacheWrite} {
		if n == nil {
			complete = false
		} else {
			sum += *n
		}
	}
	return sum, complete
}

func validTokens(tokens PairedTokens) bool {
	for _, value := range tokenParts(tokens) {
		if value != nil && (*value < 0 || *value > 1<<40) {
			return false
		}
	}
	return true
}

func tokenParts(t PairedTokens) [4]*int64 {
	return [4]*int64{t.UncachedInput, t.CacheRead, t.CacheWrite, t.Output}
}

func rateParts(p PairedRate) [4]*float64 {
	return [4]*float64{p.UncachedInput, p.CacheRead, p.CacheWrite, p.Output}
}

func (prices PairedPrices) Validate() error {
	for provider, models := range prices {
		for model, rate := range models {
			for _, value := range rateParts(rate) {
				if !validMeasurement(value) {
					return fmt.Errorf("invalid price for %s/%s", provider, model)
				}
			}
		}
	}
	return nil
}

func summarizePair(key pairedKey, rows map[string]*armLedger, prices PairedPrices, provider, model string) PairedCase {
	item := PairedCase{ID: key.pair, Scenario: key.scenario, Status: "insufficient_data"}
	for _, name := range pairedArms {
		item.Arms = append(item.Arms, summarizeArm(name, rows[name], prices, provider, model))
	}
	base, current, candidate := item.Arms[0], item.Arms[1], item.Arms[2]
	if candidate.Outcome == "miss" {
		item.Status = "fail"
		return item
	}
	if base.Outcome == "invalid" || base.Outcome == "miss" {
		return item
	}
	if candidate.Outcome != "invalid" && current.Outcome != "invalid" {
		item.Status = "pass"
	}
	if item.Status == "pass" {
		item.VsOMPUSD = pairedDelta(candidate.CostUSD, base.CostUSD)
		item.VsOMPElapsedMS = pairedDelta(candidate.ElapsedMS, base.ElapsedMS)
		item.VsOMPInput = compareInput(base, candidate)
		if current.Outcome != "miss" {
			item.VsCurrentInput = compareInput(current, candidate)
			item.VsCurrentUSD = pairedDelta(candidate.CostUSD, current.CostUSD)
			item.VsCurrentElapsedMS = pairedDelta(candidate.ElapsedMS, current.ElapsedMS)
		}
	}
	return item
}

func compareInput(base, candidate PairedArm) *InputSavings {
	if base.InputTokens == nil || candidate.InputTokens == nil || *base.InputTokens == 0 || *candidate.InputTokens == 0 ||
		base.FailedRequests != 0 || candidate.FailedRequests != 0 {
		return nil
	}
	return inputSavings(*base.InputTokens, *candidate.InputTokens)
}

func pairedDelta(candidate, base *float64) *float64 {
	if candidate == nil || base == nil {
		return nil
	}
	result := *candidate - *base
	return &result
}

func summarizeArm(name string, row *armLedger, prices PairedPrices, provider, model string) PairedArm {
	arm := PairedArm{Arm: name, Outcome: "invalid", Reason: "missing arm outcome"}
	if row == nil {
		return arm
	}
	if e := row.terminal; e != nil {
		arm.Outcome, arm.Reason, arm.ElapsedMS, arm.LookupRounds, arm.GatewayOverheadMS = e.Outcome, e.Reason, e.ElapsedMS, e.Lookups, e.OverheadMS
	}
	var totals [4]int64
	var input int64
	completeInput := true
	var unknown [4]bool
	var mainRoute, invalidRoute, sawMain bool
	var successfulLookup bool
	var times []float64
	var cost float64
	priced := true
	arm.Requests = len(row.requests)
	for _, request := range row.requests {
		success := request.Status >= 200 && request.Status < 300 && !request.TransportError && !request.DownstreamErr &&
			(request.ResponseStatus == "" || request.ResponseStatus == "completed")
		if !success {
			arm.FailedRequests++
		}
		if request.Operation == "local:responses" || request.Operation == "mcp" ||
			strings.HasPrefix(request.Operation, "mcp:") || strings.HasPrefix(request.Operation, "omp:") {
			switch request.Operation {
			case "mcp:foldport_search", "mcp:foldport_retrieve", "mcp:foldport_expand", "mcp:foldport_search_batch", "mcp:foldport_retrieve_batch", "mcp:search_context_batch", "mcp:search_context":
				arm.LookupCalls++
				successfulLookup = successfulLookup || success
			}
			continue
		}
		arm.BillableRequests++
		if request.InputTotal != nil {
			input += *request.InputTotal
		} else if volume, complete := request.inputVolume(); complete {
			input += volume
		} else {
			completeInput = false
		}
		if request.Operation == "main" {
			invalidRoute = invalidRoute || request.Issue == "route_drift" || request.Issue == "route_missing"
			if success {
				verified := request.Provider == provider && request.RouteModel == model
				mainRoute = mainRoute || verified
				invalidRoute = invalidRoute || !verified
			}
			if success && request.TTFT != nil {
				times = append(times, *request.TTFT)
				if !sawMain {
					arm.firstTTFT = append(arm.firstTTFT, *request.TTFT)
				} else {
					arm.followupTTFT = append(arm.followupTTFT, *request.TTFT)
				}
			}
			sawMain = true
		}
		rate := rateParts(prices[request.Provider][request.Model])
		for i, value := range tokenParts(request.Tokens) {
			if value == nil {
				unknown[i], priced = true, false
				continue
			}
			totals[i] += *value
			if *value == 0 {
				continue
			}
			if rate[i] == nil {
				priced = false
			} else {
				cost += float64(*value) * (*rate[i] / 1e6)
			}
		}
	}
	if arm.BillableRequests > 0 {
		tokens := [4]*int64{}
		for i := range tokens {
			if !unknown[i] {
				tokens[i] = &totals[i]
			}
		}
		arm.Tokens = PairedTokens{tokens[0], tokens[1], tokens[2], tokens[3]}
		if completeInput {
			arm.InputTokens = &input
		}
		if priced && validMeasurement(&cost) {
			arm.CostUSD = &cost
		}
	}
	if (arm.Outcome == "direct_hit" || arm.Outcome == "recalled_hit") && (!mainRoute || invalidRoute) {
		arm.Outcome, arm.Reason = "invalid", "verified main route unavailable"
	}
	if arm.Outcome == "recalled_hit" && (!successfulLookup || arm.LookupCalls < arm.LookupRounds) {
		arm.Outcome, arm.Reason = "invalid", "missing successful archive lookup evidence"
	}
	arm.TTFTSamples = len(times)
	arm.TTFTMedianMS, arm.TTFTP95MS = summarizeTTFT(times)
	return arm
}

func summarizeTTFT(times []float64) (median, p95 *float64) {
	if len(times) == 0 {
		return nil, nil
	}
	slices.Sort(times)
	middle := (times[(len(times)-1)/2] + times[len(times)/2]) / 2
	median = &middle
	if len(times) >= 20 {
		p95 = &times[int(math.Ceil(float64(len(times))*0.95))-1]
	}
	return median, p95
}

func (r *PairedReport) ToEvalRun() EvalRun {
	detail, _ := json.Marshal(r)
	return EvalRun{Kind: "l3_paired", Suite: r.Suite, CreatedAt: r.GeneratedAt, CommitSHA: r.CommitSHA,
		Status: r.Status, Passed: r.Status == "pass", Summary: r.Summary, DetailsRaw: string(detail)}
}
