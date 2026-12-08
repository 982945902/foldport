package eval

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

const CurrentSchemaVersion = 1

// Evaluate collects L1 online telemetry across available sources, runs cache
// bust auto-attribution, computes the 4-dimension metrics and health score,
// and attaches recent L2/L3 eval_runs when eval.sqlite is present.
func Evaluate(ctx context.Context, cfg Config) (*Report, error) {
	now := cfg.Now
	if now.IsZero() {
		now = time.Now()
	}
	window := cfg.Window
	if window <= 0 {
		window = 24 * time.Hour
	}
	since := now.Add(-window)

	report := &Report{
		SchemaVersion: CurrentSchemaVersion,
		GeneratedAt:   now,
		Window:        formatWindow(window),
		WindowSeconds: int64(window.Seconds()),
		Since:         since,
		Until:         now,
		ROI: ROIMetrics{
			TrackedSide: &TrafficStats{},
		},
		Cache: CacheMetrics{
			BustByCause: make(map[string]CauseSummary),
			Busts:       []CacheBust{},
		},
		Policy: PolicyMetrics{
			OfferBudgetBytes: offerNoticeBudgetBytes,
			OfferNotices:     []OfferNoticeStatus{},
		},
		Health: HealthSummary{
			Alerts: []Alert{},
		},
		Sessions: []SessionMetrics{},
		Buckets:  []TimeBucket{},
		Runs:     []EvalRun{},
	}

	// 1. Foldport SQLite metrics & archive (core)
	fpData := &foldportSnapshotData{bySession: make(map[string]*foldportSessionRow)}
	if cfg.StateDir != "" {
		ok, err := collectFoldportMetrics(ctx, cfg.StateDir, since, fpData)
		report.Sources.FoldportMetrics = ok
		if err != nil {
			report.Sources.Warnings = append(report.Sources.Warnings, "prompt-metrics 读取失败: "+err.Error())
		}
		ok, err = collectFoldportArchive(ctx, cfg.StateDir, fpData)
		report.Sources.FoldportArchive = ok
		if err != nil {
			report.Sources.Warnings = append(report.Sources.Warnings, "archive 读取失败: "+err.Error())
		}
	}

	// 2. Foldport log events (optional)
	logs, logOK, err := collectFoldportLog(cfg.LogPath, since, now, now.Location())
	report.Sources.FoldportLog = logOK
	if err != nil {
		report.Sources.Warnings = append(report.Sources.Warnings, "foldport log 读取失败: "+err.Error())
	}

	// 3. Magpie usage.jsonl (optional)
	magpie, magpieOK, err := collectMagpieUsage(cfg.MagpieUsagePath, since, now)
	report.Sources.MagpieUsage = magpieOK
	if err != nil {
		report.Sources.Warnings = append(report.Sources.Warnings, "Magpie usage 读取失败: "+err.Error())
	}

	// 4. OMP session JSONL fidelity telemetry (optional)
	ompData, ompOK, err := collectOMPSessions(cfg.OMPDir, since, now)
	report.Sources.OMPSessions = ompOK
	if err != nil {
		report.Sources.Warnings = append(report.Sources.Warnings, "OMP 会话日志读取失败: "+err.Error())
	}

	// Assemble Foldport policy & fidelity metrics
	report.ROI.FoldportSavedTokens = fpData.totalSavedTokens
	report.ROI.FirstSavedTokens = fpData.firstSavedTokens
	report.ROI.ReplaySavedTokens = fpData.replaySavedTokens

	report.Fidelity.EvalTrimmedCount = fpData.evalTrimmed
	report.Fidelity.EvalLegacyCount = fpData.evalLegacy
	report.Fidelity.JevTrimmedCount = fpData.jevTrimmed
	report.Fidelity.JevFullPinnedCount = fpData.jevFullPinned
	report.Fidelity.ToolTrimAttempts = logs.toolTrimAttempts
	report.Fidelity.ToolTrimFallbackCount = logs.toolTrimFallbacks
	if logs.toolTrimAttempts > 0 {
		report.Fidelity.ToolTrimFallbackRate = float64(logs.toolTrimFallbacks) / float64(logs.toolTrimAttempts)
	}

	report.Policy.ActiveSummaries = fpData.activeSummaries
	report.Policy.PendingFolds = fpData.pendingFolds
	report.Policy.OfferNoticesActive = len(fpData.offerNotices)
	report.Policy.MaxOfferNoticeBytes = fpData.maxOfferBytes
	report.Policy.OfferNotices = fpData.offerNotices
	report.Policy.HistorySummaryCalls = logs.summaryCalls
	report.Policy.HistorySummaryFailures = logs.summaryFailures
	if logs.summaryCalls > 0 {
		report.Policy.HistorySummaryFailureRate = float64(logs.summaryFailures) / float64(logs.summaryCalls)
	}
	for _, tsList := range logs.offersIssued {
		for _, ts := range tsList {
			if !ts.Before(since) && !ts.After(now) {
				report.Policy.OffersIssuedCount++
			}
		}
	}
	for _, evList := range logs.submittedApplied {
		for _, ev := range evList {
			if !ev.at.Before(since) && !ev.at.After(now) {
				report.Policy.SubmittedBatchesApplied++
			}
		}
	}

	if ompData != nil {
		report.Fidelity.RetrieveCalls = ompData.retrieveCalls
		report.Fidelity.SearchCalls = ompData.searchCalls
		report.Fidelity.RefSearchCalls = ompData.refSearchCalls
		report.Fidelity.SubmitSummaryCalls = ompData.submitSummaryCalls
		report.Fidelity.TaskCheckpointCalls = ompData.taskCheckpointCalls
		report.Fidelity.CheckpointLoopCount = ompData.checkpointLoops
		report.Fidelity.EarlyRetrieveCount = ompData.earlyRetrieveCount
		if ompData.retrieveCalls > 0 {
			report.Fidelity.EarlyRetrieveRate = float64(ompData.earlyRetrieveCount) / float64(ompData.retrieveCalls)
		}
	}

	// Assemble Magpie ROI, cache bust attribution, per-session rollup, and time buckets
	sessionMap := make(map[string]*SessionMetrics)
	ensureSession := func(id string) *SessionMetrics {
		s := sessionMap[id]
		if s == nil {
			s = &SessionMetrics{Session: id}
			sessionMap[id] = s
		}
		return s
	}

	for id, row := range fpData.bySession {
		if !row.latestAt.IsZero() && row.latestAt.Before(since) {
			continue
		}
		s := ensureSession(id)
		s.Group = row.group
		s.FoldportSavedTokens = row.savedTokens
		s.LatestContextTokens = row.latestContext
		s.LatestWindow = row.latestWindow
		if s.Model == "" {
			s.Model = row.latestModel
		}
	}

	if ompData != nil {
		for id, sf := range ompData.bySession {
			s := ensureSession(id)
			s.RetrieveCalls = sf.retrieveCalls
			s.SearchCalls = sf.searchCalls
			s.RefSearchCalls = sf.refSearchCalls
			s.EarlyRetrieveCount = sf.earlyRetrieveCount
		}
	}

	for id, tsList := range logs.offersIssued {
		count := 0
		for _, ts := range tsList {
			if !ts.Before(since) && !ts.After(now) {
				count++
			}
		}
		if count > 0 {
			ensureSession(id).OffersIssued = count
		}
	}

	if magpie != nil {
		report.ROI.Main = magpie.main
		report.ROI.Side = magpie.side
		report.ROI.SideByPurpose = magpie.sideByPurpose
		report.ROI.Advisor = magpie.advisor
		*report.ROI.TrackedSide = magpie.trackedSide
		report.ROI.Aux = magpie.aux
		report.ROI.UpstreamTrafficAvailable = magpie.main.Requests > 0 || magpie.side.Requests > 0 || magpie.advisor.Requests > 0 || magpie.aux.Requests > 0
		if magpie.main.UncachedTokens > 0 {
			report.ROI.SideToMainUncachedRatio = float64(magpie.side.UncachedTokens) / float64(magpie.main.UncachedTokens)
			report.ROI.TrackedSideToMainUncachedRatio = float64(magpie.trackedSide.UncachedTokens) / float64(magpie.main.UncachedTokens)
		}

		report.Cache.HitRate = magpie.main.CacheHitRate
		report.Cache.TotalRequests = magpie.main.Requests
		report.Cache.FullResends = magpie.main.FullResends
		report.Cache.ZeroCache = magpie.main.ZeroCache
		if magpie.main.Requests > 0 {
			report.Cache.WSIncrementalRate = float64(magpie.main.IncrementalWS) / float64(magpie.main.Requests)
		}

		busts := attributeCacheBusts(magpie.bySession, logs)
		report.Cache.Busts = busts
		report.Cache.BustCount = len(busts)
		var totalWasteTokens int64
		var totalWasteUSD float64
		for _, b := range busts {
			totalWasteTokens += b.WastedTokens
			totalWasteUSD += b.WastedUSD
			cs := report.Cache.BustByCause[b.Cause]
			cs.Cause = b.Cause
			cs.Count++
			cs.WastedTokens += b.WastedTokens
			cs.WastedUSD += b.WastedUSD
			report.Cache.BustByCause[b.Cause] = cs

			sm := ensureSession(b.Session)
			sm.BustCount++
			sm.BustWastedTokens += b.WastedTokens
		}
		report.ROI.CacheBustWasteTokens = totalWasteTokens
		report.ROI.CacheBustWasteUSD = totalWasteUSD

		report.ROI.UpstreamCacheDiscountUSD = magpie.upstreamCacheDiscountUSD
		for id, reqs := range magpie.bySession {
			sm := ensureSession(id)
			for _, r := range reqs {
				sm.Requests++
				if r.isFullResend {
					sm.FullResends++
				}
				if r.cachedRead == 0 && (r.uncachedIn > 0 || r.output > 0) {
					sm.ZeroCache++
				}
				sm.UncachedTokens += r.uncachedIn
				sm.CachedTokens += r.cachedRead
				sm.EstimatedUSD += estimateCostUSD(r.model, r.uncachedIn, r.cachedRead, r.output)
				if r.model != "" {
					sm.Model = r.model
				}
			}
			tot := sm.UncachedTokens + sm.CachedTokens
			if tot > 0 {
				sm.CacheHitRate = float64(sm.CachedTokens) / float64(tot)
			}
		}
		// Foldport-attributable window net ROI requires same-window Foldport savings delta or
		// control comparison; ordinary upstream cache discount alone must not be attributed to Foldport.
		report.ROI.WindowROIDataAvailable = false
		report.ROI.NetROIUSD = 0

		report.Buckets = buildTimeBuckets(since, now, window, magpie.bySession, busts)
	}

	for _, sm := range sessionMap {
		if sm.Requests == 0 && sm.RetrieveCalls == 0 && sm.SearchCalls == 0 && sm.OffersIssued == 0 && sm.FoldportSavedTokens == 0 {
			continue
		}
		report.Sessions = append(report.Sessions, *sm)
	}
	slices.SortFunc(report.Sessions, func(a, b SessionMetrics) int {
		if a.Requests != b.Requests {
			return b.Requests - a.Requests
		}
		if a.EstimatedUSD != b.EstimatedUSD {
			if b.EstimatedUSD > a.EstimatedUSD {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Session, b.Session)
	})

	// Attach recent L2/L3 eval_runs from eval.sqlite if present.
	if cfg.StateDir != "" {
		if store, err := OpenStoreReadOnly(DefaultStorePath(cfg.StateDir)); err == nil {
			if runs, err := store.ListRuns(ctx, 20); err == nil {
				report.Runs = runs
			}
			store.Close()
		}
	}

	scoreAndAlert(report)
	return report, nil
}

func buildTimeBuckets(since, until time.Time, window time.Duration, bySession map[string][]magpieReq, busts []CacheBust) []TimeBucket {
	step := time.Hour
	labelFmt := "15:04"
	switch {
	case window <= 3*time.Hour:
		step = 15 * time.Minute
	case window <= 24*time.Hour:
		step = time.Hour
	case window <= 72*time.Hour:
		step = 3 * time.Hour
		labelFmt = "01-02 15h"
	default:
		step = 6 * time.Hour
		labelFmt = "01-02 15h"
	}

	start := since.Truncate(step)
	var buckets []TimeBucket
	for t := start; t.Before(until); t = t.Add(step) {
		buckets = append(buckets, TimeBucket{
			Start: t,
			Label: t.In(until.Location()).Format(labelFmt),
		})
	}
	if len(buckets) == 0 {
		return buckets
	}

	idxFor := func(ts time.Time) int {
		if ts.Before(start) {
			return -1
		}
		idx := int(ts.Sub(start) / step)
		if idx >= len(buckets) {
			idx = len(buckets) - 1
		}
		return idx
	}

	for _, reqs := range bySession {
		for _, r := range reqs {
			idx := idxFor(r.at)
			if idx < 0 {
				continue
			}
			buckets[idx].MainRequests++
			buckets[idx].MainUncached += r.uncachedIn
			buckets[idx].MainCached += r.cachedRead
		}
	}
	for _, b := range busts {
		idx := idxFor(b.At)
		if idx < 0 {
			continue
		}
		buckets[idx].BustCount++
		buckets[idx].BustWasteTokens += b.WastedTokens
	}
	for i := range buckets {
		tot := buckets[i].MainUncached + buckets[i].MainCached
		if tot > 0 {
			buckets[i].MainHitRate = float64(buckets[i].MainCached) / float64(tot)
		}
	}
	return buckets
}

func scoreAndAlert(r *Report) {
	hasAnySource := r.Sources.FoldportMetrics || r.Sources.FoldportArchive || r.Sources.FoldportLog || r.Sources.MagpieUsage || r.Sources.OMPSessions
	hasAnyObservation := r.ROI.UpstreamTrafficAvailable ||
		r.Policy.ActiveSummaries > 0 || r.Policy.OffersIssuedCount > 0 || r.Policy.HistorySummaryCalls > 0 ||
		r.Fidelity.JevTrimmedCount > 0 || r.Fidelity.RetrieveCalls > 0 || r.Fidelity.SearchCalls > 0 ||
		len(r.Sessions) > 0
	if !hasAnySource || !hasAnyObservation {
		r.Health.Status = "insufficient_data"
		r.Health.Score = 0
		r.Health.Grade = "N/A"
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: "low",
			Code:     "INSUFFICIENT_DATA",
			Title:    "数据不足",
			Detail:   "当前时间窗口内缺少可用遥测数据或观测样本，暂不给出健康评分与窗口 ROI。",
		})
		return
	}

	r.Health.Status = "ok"
	score := 100.0

	// 1. Cache Hit Rate (up to -40 pts)
	if r.Sources.MagpieUsage && r.Cache.TotalRequests >= 5 {
		if r.Cache.HitRate < 0.96 {
			penalty := (0.96 - r.Cache.HitRate) * 200.0 // -20 pts per 10% drop
			score -= min(40.0, penalty)
		}
		if r.Cache.HitRate < 0.90 {
			r.Health.Alerts = append(r.Health.Alerts, Alert{
				Severity: "high",
				Code:     "CACHE_HIT_LOW",
				Title:    fmt.Sprintf("主会话缓存命中率偏低（%.1f%%）", r.Cache.HitRate*100),
				Detail:   fmt.Sprintf("窗口内共 %d 次主请求，FULL 重传 %d 次，0 缓存 %d 次。", r.Cache.TotalRequests, r.Cache.FullResends, r.Cache.ZeroCache),
			})
		}
	}

	// 2. Offer Notice Budget Thrash & Unknown Cache Busts (up to -25 pts)
	if cs, ok := r.Cache.BustByCause[CauseOfferNoticeBudget]; ok && cs.Count >= 2 {
		score -= min(15.0, float64(cs.Count)*2.5)
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: "high",
			Code:     "OFFER_NOTICE_BUDGET_THRASH",
			Title:    fmt.Sprintf("触发 %d 次 offerNoticeBudget 清零抖动", cs.Count),
			Detail:   fmt.Sprintf("高压无节流发 offer 顶满 24KiB 预算后清空重放，累计浪费 %s uncached tokens（约 $%.2f）。", formatInt64(cs.WastedTokens), cs.WastedUSD),
		})
	}
	if cs, ok := r.Cache.BustByCause[CauseUnknownPrefixMutate]; ok && cs.Count > 0 {
		score -= min(15.0, float64(cs.Count)*4.0)
		sev := "medium"
		if cs.WastedTokens >= 200_000 {
			sev = "high"
		}
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: sev,
			Code:     "UNKNOWN_CACHE_BUSTS",
			Title:    fmt.Sprintf("存在 %d 次未归因缓存跌穿", cs.Count),
			Detail:   fmt.Sprintf("累计浪费 %s uncached tokens（约 $%.2f），需排查前缀变动或上游分片切换。", formatInt64(cs.WastedTokens), cs.WastedUSD),
		})
	}

	// 3. omp-side spend discipline (up to -15 pts)
	trackedSide := r.ROI.TrackedSide
	trackedRatio := r.ROI.TrackedSideToMainUncachedRatio
	if r.Sources.MagpieUsage && trackedSide != nil && trackedSide.Requests > 0 && trackedRatio >= 0.50 {
		score -= min(15.0, trackedRatio*6.0)
		sev := "medium"
		if trackedRatio >= 1.0 {
			sev = "high"
		}
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: sev,
			Code:     "OMP_SIDE_SPEND_HIGH",
			Title:    fmt.Sprintf("计入评分的 omp-side 未缓存消耗是主会话的 %.2fx", trackedRatio),
			Detail:   fmt.Sprintf("共 %d 次侧请求（缓存命中 %.1f%%），消耗 %s uncached tokens（约 $%.2f）。", trackedSide.Requests, trackedSide.CacheHitRate*100, formatInt64(trackedSide.UncachedTokens), trackedSide.EstimatedUSD),
		})
	}

	// 4. Fidelity: early re-fetch & task_checkpoint loops (up to -15 pts)
	if r.Fidelity.CheckpointLoopCount > 0 {
		score -= min(10.0, float64(r.Fidelity.CheckpointLoopCount)*5.0)
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: "high",
			Code:     "TASK_CHECKPOINT_LOOP",
			Title:    fmt.Sprintf("检测到 %d 个会话出现 task_checkpoint 异常循环", r.Fidelity.CheckpointLoopCount),
			Detail:   "10 轮内连续调用 ≥3 次 foldport_task_checkpoint，可能导致重复保存与前缀震荡。",
		})
	}
	if r.Fidelity.RetrieveCalls >= 5 && r.Fidelity.EarlyRetrieveRate >= 0.35 {
		score -= min(10.0, (r.Fidelity.EarlyRetrieveRate-0.25)*30.0)
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: "medium",
			Code:     "EARLY_RETRIEVE_HIGH",
			Title:    fmt.Sprintf("折叠后早回查率偏高（%.1f%%）", r.Fidelity.EarlyRetrieveRate*100),
			Detail:   fmt.Sprintf("%d/%d 次 foldport_retrieve 发生在提交摘要或 checkpoint 后 ≤3 轮内，提示可能折叠过早或保留窗口过短。", r.Fidelity.EarlyRetrieveCount, r.Fidelity.RetrieveCalls),
		})
	}

	// 5. Policy health: summary failures & offer notice pressure (up to -10 pts)
	if r.Policy.HistorySummaryCalls >= 5 && r.Policy.HistorySummaryFailureRate >= 0.15 {
		score -= min(8.0, r.Policy.HistorySummaryFailureRate*25.0)
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: "medium",
			Code:     "SUMMARY_FAILURE_HIGH",
			Title:    fmt.Sprintf("history_summary 失败/超时率 %.1f%%", r.Policy.HistorySummaryFailureRate*100),
			Detail:   fmt.Sprintf("窗口内 %d/%d 次后台摘要未成功生成（回退原历史）。", r.Policy.HistorySummaryFailures, r.Policy.HistorySummaryCalls),
		})
	}
	if r.Policy.MaxOfferNoticeBytes >= offerNoticeBudgetBytes*75/100 {
		score -= 4.0
		r.Health.Alerts = append(r.Health.Alerts, Alert{
			Severity: "low",
			Code:     "OFFER_NOTICE_NEAR_BUDGET",
			Title:    fmt.Sprintf("活跃 offer_notices 接近 24KiB 预算上限（%d B）", r.Policy.MaxOfferNoticeBytes),
			Detail:   "接近预算阈值后下一次发 offer 将触发清空重放，建议关注高压会话。",
		})
	}

	finalScore := int(math.Round(max(0.0, min(100.0, score))))
	r.Health.Score = finalScore
	switch {
	case finalScore >= 90:
		r.Health.Grade = "A"
	case finalScore >= 75:
		r.Health.Grade = "B"
	case finalScore >= 60:
		r.Health.Grade = "C"
	default:
		r.Health.Grade = "D"
	}
}

// RenderMarkdown renders a concise, human-readable Markdown summary of an L1 report.
func RenderMarkdown(r *Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Foldport Eval Report (%s)\n\n", r.Window)
	fmt.Fprintf(&b, "- **Generated**: %s (Window: `%s` → `%s`)\n", r.GeneratedAt.Format(time.RFC3339), r.Since.Format("01-02 15:04"), r.Until.Format("01-02 15:04"))
	if r.Health.Status == "insufficient_data" {
		fmt.Fprintf(&b, "- **Health Score**: **数据不足 (N/A)**\n")
	} else {
		fmt.Fprintf(&b, "- **Health Score**: **%d / 100 (Grade %s)**\n", r.Health.Score, r.Health.Grade)
	}
	fmt.Fprintf(&b, "- **Sources**: FoldportMetrics=%v, Archive=%v, Log=%v, Magpie=%v, OMP=%v\n\n",
		r.Sources.FoldportMetrics, r.Sources.FoldportArchive, r.Sources.FoldportLog, r.Sources.MagpieUsage, r.Sources.OMPSessions)

	if len(r.Health.Alerts) > 0 {
		b.WriteString("## Alerts\n")
		for _, a := range r.Health.Alerts {
			fmt.Fprintf(&b, "- **[%s] %s**: %s\n", strings.ToUpper(a.Severity), a.Title, a.Detail)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 1. ROI & Traffic\n")
	fmt.Fprintf(&b, "| Channel | Requests | FULL | ZeroCR | Uncached In | Cache Read | Hit Rate | Est. USD |\n")
	fmt.Fprintf(&b, "|---|---:|---:|---:|---:|---:|---:|---:|\n")
	writeTrafficRow(&b, "Main Sessions", r.ROI.Main)
	writeTrafficRow(&b, "omp-side（合计）", r.ROI.Side)
	for _, purpose := range slices.Sorted(maps.Keys(r.ROI.SideByPurpose)) {
		label := sidePurposeLabel(purpose)
		if acceptedSidePurpose(purpose) {
			label += "（已接受）"
		}
		writeTrafficRow(&b, label, r.ROI.SideByPurpose[purpose])
	}
	if r.ROI.TrackedSide != nil {
		writeTrafficRow(&b, "计入评分的侧通道", *r.ROI.TrackedSide)
		writeTrafficRow(&b, "Advisor", r.ROI.Advisor)
	}
	writeTrafficRow(&b, "Foldport Aux", r.ROI.Aux)
	if r.ROI.UpstreamTrafficAvailable {
		fmt.Fprintf(&b, "\n- Upstream Cache Discount (window, non-Foldport-attributed): **$%.2f** | Cache Bust Waste: **$%.2f** (%s tok) | Aux Cost: **$%.2f**\n",
			r.ROI.UpstreamCacheDiscountUSD, r.ROI.CacheBustWasteUSD, formatInt64(r.ROI.CacheBustWasteTokens), r.ROI.Aux.EstimatedUSD)
		if r.ROI.TrackedSide != nil && r.ROI.Main.UncachedTokens > 0 {
			fmt.Fprintf(&b, "- 计入评分的侧通道 / 主会话未缓存 Token **%.2fx**\n", r.ROI.TrackedSideToMainUncachedRatio)
		}
	}
	if r.ROI.WindowROIDataAvailable {
		fmt.Fprintf(&b, "- **Foldport Window Net ROI**: **$%.2f**\n", r.ROI.NetROIUSD)
	} else {
		b.WriteString("- **Foldport Window Net ROI**: **数据不足**（缺少同窗口可归因增量或对照基线，未将普通上游缓存折扣或历史累计节省混入）\n")
	}
	fmt.Fprintf(&b, "- Cumulative Foldport Saved Tokens (active sessions in window, separate from window ROI): **%s** (first=%s, replay=%s)\n\n",
		formatInt64(r.ROI.FoldportSavedTokens), formatInt64(r.ROI.FirstSavedTokens), formatInt64(r.ROI.ReplaySavedTokens))

	b.WriteString("## 2. Cache Bust Attribution\n")
	if len(r.Cache.BustByCause) == 0 {
		b.WriteString("- No significant cache busts detected in this window.\n\n")
	} else {
		b.WriteString("| Cause | Count | Wasted Uncached Tokens | Est. Waste USD |\n|---|---:|---:|---:|\n")
		causes := make([]CauseSummary, 0, len(r.Cache.BustByCause))
		for _, cs := range r.Cache.BustByCause {
			causes = append(causes, cs)
		}
		slices.SortFunc(causes, func(a, b CauseSummary) int {
			if a.WastedTokens != b.WastedTokens {
				if b.WastedTokens > a.WastedTokens {
					return 1
				}
				return -1
			}
			return b.Count - a.Count
		})
		for _, cs := range causes {
			fmt.Fprintf(&b, "| `%s` | %d | %s | $%.2f |\n", cs.Cause, cs.Count, formatInt64(cs.WastedTokens), cs.WastedUSD)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 3. Fidelity & Policy Health\n")
	fmt.Fprintf(&b, "- Retrieve=%d (early ≤3 turns: %d / %.1f%%) | Search=%d (in-ref: %d) | SubmitSummary=%d | TaskCheckpoint=%d (loops=%d)\n",
		r.Fidelity.RetrieveCalls, r.Fidelity.EarlyRetrieveCount, r.Fidelity.EarlyRetrieveRate*100,
		r.Fidelity.SearchCalls, r.Fidelity.RefSearchCalls, r.Fidelity.SubmitSummaryCalls,
		r.Fidelity.TaskCheckpointCalls, r.Fidelity.CheckpointLoopCount)
	fmt.Fprintf(&b, "- Jev Trimmed=%d (eval2=%d, eval1=%d, FULL-pinned=%d) | ToolTrim attempts=%d (inline_fallback=%.1f%%)\n",
		r.Fidelity.JevTrimmedCount, r.Fidelity.EvalTrimmedCount, r.Fidelity.EvalLegacyCount, r.Fidelity.JevFullPinnedCount,
		r.Fidelity.ToolTrimAttempts, r.Fidelity.ToolTrimFallbackRate*100)
	fmt.Fprintf(&b, "- Active Summaries=%d | Pending Folds=%d | Offers Issued=%d | Submitted Batches Applied=%d | HistorySummary failures=%d/%d (%.1f%%)\n",
		r.Policy.ActiveSummaries, r.Policy.PendingFolds, r.Policy.OffersIssuedCount, r.Policy.SubmittedBatchesApplied,
		r.Policy.HistorySummaryFailures, r.Policy.HistorySummaryCalls, r.Policy.HistorySummaryFailureRate*100)
	return b.String()
}

func sidePurposeLabel(purpose string) string {
	switch purpose {
	case "composer-prediction":
		return "输入预测"
	case "recap":
		return "会话回顾"
	case "task-completion-probe":
		return "任务完成探测"
	case "other":
		return "其他"
	case "unknown":
		return "用途未知"
	default:
		return purpose
	}
}

func writeTrafficRow(b *strings.Builder, name string, t TrafficStats) {
	fmt.Fprintf(b, "| %s | %d | %d | %d | %s | %s | %.1f%% | $%.2f |\n",
		name, t.Requests, t.FullResends, t.ZeroCache,
		formatInt64(t.UncachedTokens), formatInt64(t.CachedTokens), t.CacheHitRate*100, t.EstimatedUSD)
}

func formatWindow(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.String()
}

func formatInt64(v int64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	s := fmt.Sprintf("%d", v)
	n := len(s)
	if n <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var out strings.Builder
	if neg {
		out.WriteByte('-')
	}
	rem := n % 3
	if rem > 0 {
		out.WriteString(s[:rem])
		if n > rem {
			out.WriteByte(',')
		}
	}
	for i := rem; i < n; i += 3 {
		out.WriteString(s[i : i+3])
		if i+3 < n {
			out.WriteByte(',')
		}
	}
	return out.String()
}
