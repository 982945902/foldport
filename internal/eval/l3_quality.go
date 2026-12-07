package eval

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const QualitySuiteName = "summary-audit-v1"

// QualityConfig configures L3 summary quality & anchor-grounding auditing.
type QualityConfig struct {
	StateDir    string
	SampleLimit int
	PassScore   float64
	CommitSHA   string
}

// QualityReport summarizes L3 structural, grounding, hygiene, and decision-signal quality
// across sampled history_summaries from Foldport archive databases.
type QualityReport struct {
	Suite                 string           `json:"suite"`
	GeneratedAt           time.Time        `json:"generatedAt"`
	CommitSHA             string           `json:"commitSha,omitempty"`
	Status                string           `json:"status"` // "pass", "fail", "insufficient_data"
	Sampled               int              `json:"sampled"`
	GroundedWithSource    int              `json:"groundedWithSource"`
	Passed                bool             `json:"passed"`
	Score                 float64          `json:"score"`
	AvgTopicStructure     float64          `json:"avgTopicStructure"`
	AvgEvidenceGrounding  float64          `json:"avgEvidenceGrounding"`
	AvgHygieneNoLeak      float64          `json:"avgHygieneNoLeak"`
	AvgDecisionSignal     float64          `json:"avgDecisionSignal"`
	MedianCompressionPct  float64          `json:"medianCompressionPct"`
	MedianAnchorRecallPct float64          `json:"medianAnchorRecallPct"`
	LeakCount             int              `json:"leakCount"`
	WeakCount             int              `json:"weakCount"`
	WorstSamples          []SummaryAudit   `json:"worstSamples"`
}

type SummaryAudit struct {
	Group           string   `json:"group"`
	Session         string   `json:"session"`
	Ref             string   `json:"ref"`
	Topic           string   `json:"topic"`
	SummaryChars    int      `json:"summaryChars"`
	SourceChars     int      `json:"sourceChars,omitempty"`
	CompressionPct  float64  `json:"compressionPct,omitempty"`
	AnchorRecallPct float64  `json:"anchorRecallPct,omitempty"`
	Score           float64  `json:"score"`
	TopicScore      float64  `json:"topicScore"`
	EvidenceScore   float64  `json:"evidenceScore"`
	HygieneScore    float64  `json:"hygieneScore"`
	DecisionScore   float64  `json:"decisionScore"`
	Issues          []string `json:"issues,omitempty"`
}

// EvaluateSummaryQuality samples recent history_summaries from <state>/groups/*/archive.sqlite
// and runs a deterministic 4-dimension quality & source-anchor recall audit (zero model cost).
func EvaluateSummaryQuality(ctx context.Context, cfg QualityConfig) (*QualityReport, error) {
	limit := cfg.SampleLimit
	if limit <= 0 {
		limit = 60
	}
	passScore := cfg.PassScore
	if passScore <= 0 {
		passScore = 70.0
	}

	rep := &QualityReport{
		Suite:        QualitySuiteName,
		GeneratedAt:  time.Now().UTC(),
		CommitSHA:    cfg.CommitSHA,
		WorstSamples: []SummaryAudit{},
	}

	paths, err := filepath.Glob(filepath.Join(cfg.StateDir, "groups", "*", "archive.sqlite"))
	if err != nil {
		return nil, err
	}

	perGroup := max(10, limit/max(1, len(paths)))
	var audits []SummaryAudit
	var compRatios []float64
	var recallRatios []float64

	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := filepath.Base(filepath.Dir(path))
		db, err := openReadOnlySQLite(path)
		if err != nil {
			continue
		}

		rows, err := db.QueryContext(ctx, `
			SELECT session, ref, topic, summary
			FROM history_summaries
			ORDER BY rowid DESC
			LIMIT ?`, perGroup)
		if err != nil {
			db.Close()
			continue
		}
		type rawSummary struct{ session, ref, topic, summary string }
		var batch []rawSummary
		for rows.Next() {
			var rs rawSummary
			if rows.Scan(&rs.session, &rs.ref, &rs.topic, &rs.summary) == nil {
				batch = append(batch, rs)
			}
		}
		rows.Close()

		for _, item := range batch {
			// Indexed point lookup for matching archived history_block source (if retained).
			var srcBody sql.NullString
			_ = db.QueryRowContext(ctx,
				`SELECT body FROM archive_entries WHERE session = ? AND ref = ? LIMIT 1`,
				item.session, item.ref,
			).Scan(&srcBody)

			audit := auditOneSummary(group, item.session, item.ref, item.topic, item.summary, srcBody.String)
			audits = append(audits, audit)
			if audit.SourceChars > 0 {
				rep.GroundedWithSource++
				compRatios = append(compRatios, audit.CompressionPct)
				if audit.AnchorRecallPct >= 0 {
					recallRatios = append(recallRatios, audit.AnchorRecallPct)
				}
			}
			if slices.Contains(audit.Issues, "prompt_leak") {
				rep.LeakCount++
			}
			if audit.Score < 60 {
				rep.WeakCount++
			}
			if len(audits) >= limit {
				break
			}
		}
		db.Close()
		if len(audits) >= limit {
			break
		}
	}

	rep.Sampled = len(audits)
	if rep.Sampled == 0 {
		rep.Status = "insufficient_data"
		rep.Score = 0
		rep.Passed = false
		return rep, nil
	}

	var sumTotal, sumTopic, sumEv, sumHyg, sumDec float64
	for _, a := range audits {
		sumTotal += a.Score
		sumTopic += a.TopicScore
		sumEv += a.EvidenceScore
		sumHyg += a.HygieneScore
		sumDec += a.DecisionScore
	}
	n := float64(rep.Sampled)
	rep.Score = sumTotal / n
	rep.AvgTopicStructure = sumTopic / n
	rep.AvgEvidenceGrounding = sumEv / n
	rep.AvgHygieneNoLeak = sumHyg / n
	rep.AvgDecisionSignal = sumDec / n
	rep.MedianCompressionPct = medianFloat(compRatios)
	rep.MedianAnchorRecallPct = medianFloat(recallRatios)
	rep.Passed = rep.Score >= passScore && rep.LeakCount == 0
	if rep.Passed {
		rep.Status = "pass"
	} else {
		rep.Status = "fail"
	}

	slices.SortFunc(audits, func(a, b SummaryAudit) int {
		if a.Score != b.Score {
			if a.Score < b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Ref, b.Ref)
	})
	worstN := min(8, len(audits))
	rep.WorstSamples = audits[:worstN]
	return rep, nil
}

var (
	reFileAnchor   = regexp.MustCompile(`\b[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+\b|\b[A-Za-z0-9_-]+\.(?:go|py|ts|tsx|js|mjs|json|yml|yaml|sql|sh|md|toml|log|conf|Dockerfile)\b`)
	reSymbolAnchor = regexp.MustCompile(`\b(?:\d{1,3}(?:\.\d{1,3}){3}|fp_[A-Za-z0-9_-]{8,}|[A-Za-z][A-Za-z0-9]*_[A-Za-z0-9_]{3,}|[a-z][a-z0-9]*(?:-[a-z0-9]+){2,}|[A-Z][A-Z0-9_]{3,})\b`)
	reNoiseAnchor  = regexp.MustCompile(`^(?:call_|msg_|rs_|item_|fc_|resp_|application/|text/|image/|utf-|http|https|content_type|function_call|output_text|input_text|encrypted_content|tool_call|tool_result|system_notice|finish_reason|model_usage|custom_message)`)
	reLeakPhrases  = []string{
		"use foldport_submit_summary",
		"foldport_submit_summary to summarize",
		"submit {\"summaries\":",
		"use this list only when it is the last input item",
		"<system-notice>",
	}
	reDecisionSignals = []string{
		"fixed", "verified", "confirmed", "resolved", "root cause", "next", "todo", "pending", "blocked", "passed", "failed", "switched", "updated", "added", "removed", "kept", "deferred", "completed", "ready", "remaining",
		"已修复", "已验证", "确认", "根因", "结论", "下一步", "待处理", "阻塞", "通过", "失败", "切换", "更新", "保留", "决定", "完成", "排查", "剩余", "继续", "重试", "验证", "提交",
	}
)

func auditOneSummary(group, session, ref, topic, summary, source string) SummaryAudit {
	topicTrim := strings.TrimSpace(topic)
	sumTrim := strings.TrimSpace(summary)
	sumChars := utf8.RuneCountInString(sumTrim)
	srcChars := utf8.RuneCountInString(source)

	audit := SummaryAudit{
		Group:           group,
		Session:         session,
		Ref:             ref,
		Topic:           topicTrim,
		SummaryChars:    sumChars,
		SourceChars:     srcChars,
		AnchorRecallPct: -1,
	}

	// 1. Topic & Structure Hygiene (25 pts)
	topicPts := 25.0
	if topicTrim == "" {
		topicPts -= 10
		audit.Issues = append(audit.Issues, "missing_topic")
	} else if utf8.RuneCountInString(topicTrim) > 100 {
		topicPts -= 5
		audit.Issues = append(audit.Issues, "overlong_topic")
	}
	if sumChars < 40 {
		topicPts -= 15
		audit.Issues = append(audit.Issues, "too_short")
	} else if sumChars < 80 {
		topicPts -= 5
	} else if sumChars > 3200 {
		topicPts -= 5
		audit.Issues = append(audit.Issues, "overlong_summary")
	}
	audit.TopicScore = max(0, topicPts)

	// 2. Evidence & Anchor Grounding (30 pts)
	sumAnchors := extractAnchors(sumTrim)
	evPts := 0.0
	switch {
	case len(sumAnchors) >= 4:
		evPts = 22
	case len(sumAnchors) >= 2:
		evPts = 17
	case len(sumAnchors) == 1:
		evPts = 11
	default:
		evPts = 4
		audit.Issues = append(audit.Issues, "low_concrete_evidence")
	}
	if srcChars > 0 {
		if srcChars > sumChars {
			audit.CompressionPct = float64(srcChars-sumChars) / float64(srcChars) * 100.0
		}
		srcAnchors := extractAnchors(source)
		if len(srcAnchors) > 0 {
			sumLower := strings.ToLower(sumTrim)
			hits := 0
			checked := min(12, len(srcAnchors))
			for _, a := range srcAnchors[:checked] {
				low := strings.ToLower(a)
				if strings.Contains(sumLower, low) {
					hits++
					continue
				}
				if idx := strings.LastIndex(low, "/"); idx >= 0 && idx+1 < len(low) {
					base := low[idx+1:]
					if len(base) >= 5 && strings.Contains(sumLower, base) {
						hits++
					}
				}
			}
			recall := float64(hits) / float64(checked)
			audit.AnchorRecallPct = recall * 100.0
			evPts += min(8.0, recall*12.0)
			if recall < 0.15 && checked >= 4 {
				audit.Issues = append(audit.Issues, "low_anchor_recall")
			}
		} else {
			evPts += 8.0
		}
	} else {
		// No source available in archive (expired or synthetic); award baseline grounding points if anchors exist.
		if len(sumAnchors) >= 2 {
			evPts += 8.0
		} else if len(sumAnchors) == 1 {
			evPts += 4.0
		}
	}
	audit.EvidenceScore = min(30.0, evPts)

	// 3. Hygiene & No-Leak Guard (25 pts)
	hygPts := 25.0
	lowerSum := strings.ToLower(sumTrim)
	for _, phrase := range reLeakPhrases {
		if strings.Contains(lowerSum, phrase) {
			hygPts -= 20
			audit.Issues = append(audit.Issues, "prompt_leak")
			break
		}
	}
	if !utf8.ValidString(sumTrim) {
		hygPts -= 15
		audit.Issues = append(audit.Issues, "invalid_utf8")
	}
	if hasDegenerateRepetition(sumTrim) {
		hygPts -= 15
		audit.Issues = append(audit.Issues, "repetition_loop")
	}
	audit.HygieneScore = max(0, hygPts)

	// 4. Decision / State Signal (20 pts)
	decHits := 0
	for _, kw := range reDecisionSignals {
		if strings.Contains(lowerSum, kw) {
			decHits++
		}
	}
	switch {
	case decHits >= 3:
		audit.DecisionScore = 20
	case decHits == 2:
		audit.DecisionScore = 16
	case decHits == 1:
		audit.DecisionScore = 11
	default:
		audit.DecisionScore = 5
		audit.Issues = append(audit.Issues, "missing_decision_signal")
	}

	audit.Score = audit.TopicScore + audit.EvidenceScore + audit.HygieneScore + audit.DecisionScore
	return audit
}

func extractAnchors(text string) []string {
	counts := make(map[string]int)
	canon := make(map[string]string)
	add := func(matches []string, weight int) {
		for _, m := range matches {
			k := strings.ToLower(m)
			if len(k) < 4 || reNoiseAnchor.MatchString(k) {
				continue
			}
			// Skip bare paths like /v1/responses or /tmp without filename context
			if strings.HasPrefix(k, "v1/") || strings.HasPrefix(k, "usr/") {
				continue
			}
			if _, ok := canon[k]; !ok {
				canon[k] = m
			}
			counts[k] += weight
		}
	}
	// File paths carry higher grounding signal than generic symbols.
	add(reFileAnchor.FindAllString(text, 200), 3)
	add(reSymbolAnchor.FindAllString(text, 200), 1)
	if len(counts) == 0 {
		return nil
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if counts[a] != counts[b] {
			return counts[b] - counts[a]
		}
		return strings.Compare(a, b)
	})
	limit := min(20, len(keys))
	out := make([]string, 0, limit)
	for _, k := range keys[:limit] {
		out = append(out, canon[k])
	}
	return out
}

func hasDegenerateRepetition(s string) bool {
	lines := strings.Split(s, "\n")
	if len(lines) >= 6 {
		counts := make(map[string]int)
		for _, ln := range lines {
			t := strings.TrimSpace(ln)
			if len(t) < 12 {
				continue
			}
			counts[t]++
			if counts[t] >= 4 {
				return true
			}
		}
	}
	return false
}

func medianFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	slices.Sort(cp)
	m := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[m]
	}
	return (cp[m-1] + cp[m]) / 2.0
}

func (r *QualityReport) ToEvalRun() EvalRun {
	raw, _ := json.Marshal(r)
	status := r.Status
	if status == "" {
		if r.Sampled == 0 {
			status = "insufficient_data"
		} else if r.Passed {
			status = "pass"
		} else {
			status = "fail"
		}
	}
	summary := fmt.Sprintf("sampled=%d · score=%.1f · anchor_recall=%.1f%% · compress=%.1f%% · leaks=%d · weak=%d",
		r.Sampled, r.Score, r.MedianAnchorRecallPct, r.MedianCompressionPct, r.LeakCount, r.WeakCount)
	if status == "insufficient_data" {
		summary = "数据不足（归档中无已提交历史摘要样本）"
	}
	return EvalRun{
		CreatedAt:  r.GeneratedAt,
		Kind:       "l3_quality",
		Suite:      r.Suite,
		CommitSHA:  r.CommitSHA,
		Status:     status,
		Passed:     r.Passed,
		Score:      r.Score,
		Summary:    summary,
		DetailsRaw: string(raw),
	}
}

func RenderQualityMarkdown(r *QualityReport) string {
	var b strings.Builder
	statusLabel := "PASS"
	if r.Status == "insufficient_data" || r.Sampled == 0 {
		statusLabel = "INSUFFICIENT DATA"
	} else if !r.Passed {
		statusLabel = "FAIL"
	}
	fmt.Fprintf(&b, "# Foldport L3 Summary Quality Audit (%s) — %s\n\n", r.Suite, statusLabel)
	if r.Status == "insufficient_data" || r.Sampled == 0 {
		b.WriteString("- **Status**: **数据不足**（未在归档库中找到可抽检的历史摘要记录，不计入通过/高分）\n")
		return b.String()
	}
	fmt.Fprintf(&b, "- **Sampled**: %d (with archived source: %d) | **Score**: **%.1f / 100** | **Leaks**: %d | **Weak (<60)**: %d\n",
		r.Sampled, r.GroundedWithSource, r.Score, r.LeakCount, r.WeakCount)
	fmt.Fprintf(&b, "- **Dimensions**: Topic/Structure=%.1f/25 · Evidence/Grounding=%.1f/30 · Hygiene/NoLeak=%.1f/25 · DecisionSignal=%.1f/20\n",
		r.AvgTopicStructure, r.AvgEvidenceGrounding, r.AvgHygieneNoLeak, r.AvgDecisionSignal)
	if r.GroundedWithSource > 0 {
		fmt.Fprintf(&b, "- **Source Grounding**: Median Compression=**%.1f%%** · Median Anchor Recall=**%.1f%%**\n",
			r.MedianCompressionPct, r.MedianAnchorRecallPct)
	}
	if len(r.WorstSamples) > 0 {
		b.WriteString("\n## Lowest-Scoring Samples\n| Ref | Group | Score | Chars | Recall | Issues | Topic |\n|---|---|---:|---:|---:|---|---|\n")
		for _, s := range r.WorstSamples {
			rec := "—"
			if s.AnchorRecallPct >= 0 {
				rec = fmt.Sprintf("%.0f%%", s.AnchorRecallPct)
			}
			issues := "ok"
			if len(s.Issues) > 0 {
				issues = strings.Join(s.Issues, ", ")
			}
			fmt.Fprintf(&b, "| `%s` | %s | %.1f | %d | %s | %s | %s |\n",
				s.Ref, s.Group, s.Score, s.SummaryChars, rec, issues, s.Topic)
		}
	}
	return b.String()
}
