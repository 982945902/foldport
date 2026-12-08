package eval

import "time"

// Config controls which telemetry sources L1 evaluation reads.
// Only StateDir is required; LogPath, MagpieUsagePath, and OMPDir are optional.
type Config struct {
	StateDir        string
	LogPath         string
	MagpieUsagePath string
	OMPDir          string
	Window          time.Duration
	Now             time.Time
}

// Report is a complete L1 online evaluation snapshot for a time window.
type Report struct {
	SchemaVersion int              `json:"schemaVersion"`
	GeneratedAt   time.Time        `json:"generatedAt"`
	Window        string           `json:"window"`
	WindowSeconds int64            `json:"windowSeconds"`
	Since         time.Time        `json:"since"`
	Until         time.Time        `json:"until"`
	Sources       DataSources      `json:"sources"`
	Health        HealthSummary    `json:"health"`
	ROI           ROIMetrics       `json:"roi"`
	Cache         CacheMetrics     `json:"cache"`
	Fidelity      FidelityMetrics  `json:"fidelity"`
	Policy        PolicyMetrics    `json:"policy"`
	Sessions      []SessionMetrics `json:"sessions"`
	Buckets       []TimeBucket     `json:"buckets"`
	Runs          []EvalRun        `json:"runs"`
}

type DataSources struct {
	FoldportMetrics bool     `json:"foldportMetrics"`
	FoldportArchive bool     `json:"foldportArchive"`
	FoldportLog     bool     `json:"foldportLog"`
	MagpieUsage     bool     `json:"magpieUsage"`
	OMPSessions     bool     `json:"ompSessions"`
	Warnings        []string `json:"warnings,omitempty"`
}

type HealthSummary struct {
	Status string  `json:"status"` // "ok" or "insufficient_data"
	Score  int     `json:"score"`
	Grade  string  `json:"grade"` // "A".."D" or "N/A"
	Alerts []Alert `json:"alerts"`
}

type Alert struct {
	Severity string `json:"severity"` // "high", "medium", "low"
	Code     string `json:"code"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Session  string `json:"session,omitempty"`
}

type TrafficStats struct {
	Requests       int     `json:"requests"`
	FullResends    int     `json:"fullResends"`
	IncrementalWS  int     `json:"incrementalWS"`
	ZeroCache      int     `json:"zeroCache"`
	UncachedTokens int64   `json:"uncachedTokens"`
	CachedTokens   int64   `json:"cachedTokens"`
	OutputTokens   int64   `json:"outputTokens"`
	CacheHitRate   float64 `json:"cacheHitRate"`
	EstimatedUSD   float64 `json:"estimatedUSD"`
}

type ROIMetrics struct {
	// UpstreamTrafficAvailable is true when window-scoped Magpie usage records exist.
	UpstreamTrafficAvailable bool `json:"upstreamTrafficAvailable"`

	// WindowROIDataAvailable is true only when Foldport-attributable same-window savings
	// increments or comparison data exist (ordinary upstream cache discounts alone do not qualify).
	WindowROIDataAvailable bool `json:"windowRoiAvailable"`

	Main                    TrafficStats            `json:"main"`
	Side                    TrafficStats            `json:"side"`
	SideByPurpose           map[string]TrafficStats `json:"sideByPurpose,omitempty"`
	SideToMainUncachedRatio float64                 `json:"sideToMainUncachedRatio"`
	Advisor                 TrafficStats            `json:"advisor"`
	Aux                     TrafficStats            `json:"aux"`

	// TrackedSide excludes accepted purposes and is nil on reports before purpose tracking.
	TrackedSide                    *TrafficStats `json:"trackedSide,omitempty"`
	TrackedSideToMainUncachedRatio float64       `json:"trackedSideToMainUncachedRatio"`

	// Cumulative lifetime savings reported by Foldport prompt-metrics for sessions active in this window (kept separate from window-scoped ROI).
	FoldportSavedTokens int64 `json:"foldportSavedTokens"`
	FirstSavedTokens    int64 `json:"firstSavedTokens"`
	ReplaySavedTokens   int64 `json:"replaySavedTokens"`

	// UpstreamCacheDiscountUSD is the ordinary prompt-cache read discount for main and Advisor traffic.
	UpstreamCacheDiscountUSD float64 `json:"upstreamCacheDiscountUSD"`
	CacheBustWasteTokens     int64   `json:"cacheBustWasteTokens"`
	CacheBustWasteUSD        float64 `json:"cacheBustWasteUSD"`
	NetROIUSD                float64 `json:"netROIUSD"`
}

type CacheMetrics struct {
	HitRate           float64                 `json:"hitRate"`
	WSIncrementalRate float64                 `json:"wsIncrementalRate"`
	TotalRequests     int                     `json:"totalRequests"`
	FullResends       int                     `json:"fullResends"`
	ZeroCache         int                     `json:"zeroCache"`
	BustCount         int                     `json:"bustCount"`
	BustByCause       map[string]CauseSummary `json:"bustByCause"`
	Busts             []CacheBust             `json:"busts"`
}

type CauseSummary struct {
	Cause        string  `json:"cause"`
	Count        int     `json:"count"`
	WastedTokens int64   `json:"wastedTokens"`
	WastedUSD    float64 `json:"wastedUSD"`
}

type CacheBust struct {
	At               time.Time `json:"at"`
	Session          string    `json:"session"`
	Model            string    `json:"model,omitempty"`
	Provider         string    `json:"provider,omitempty"`
	Cause            string    `json:"cause"`
	Evidence         string    `json:"evidence"`
	PrevTotalTokens  int64     `json:"prevTotalTokens"`
	TotalTokens      int64     `json:"totalTokens"`
	DeltaTokens      int64     `json:"deltaTokens"`
	PrevCachedTokens int64     `json:"prevCachedTokens"`
	CachedTokens     int64     `json:"cachedTokens"`
	UncachedTokens   int64     `json:"uncachedTokens"`
	WastedTokens     int64     `json:"wastedTokens"`
	WastedUSD        float64   `json:"wastedUSD"`
	HitRate          float64   `json:"hitRate"`
	FullResend       bool      `json:"fullResend"`
}

type FidelityMetrics struct {
	RetrieveCalls         int     `json:"retrieveCalls"`
	SearchCalls           int     `json:"searchCalls"`
	RefSearchCalls        int     `json:"refSearchCalls"`
	SubmitSummaryCalls    int     `json:"submitSummaryCalls"`
	TaskCheckpointCalls   int     `json:"taskCheckpointCalls"`
	CheckpointLoopCount   int     `json:"checkpointLoopCount"`
	EarlyRetrieveCount    int     `json:"earlyRetrieveCount"`
	EarlyRetrieveRate     float64 `json:"earlyRetrieveRate"`
	EvalTrimmedCount      int     `json:"evalTrimmedCount"`
	EvalLegacyCount       int     `json:"evalLegacyCount"`
	JevTrimmedCount       int     `json:"jevTrimmedCount"`
	JevFullPinnedCount    int     `json:"jevFullPinnedCount"`
	ToolTrimAttempts      int     `json:"toolTrimAttempts"`
	ToolTrimFallbackCount int     `json:"toolTrimFallbackCount"`
	ToolTrimFallbackRate  float64 `json:"toolTrimFallbackRate"`
}

type PolicyMetrics struct {
	ActiveSummaries           int                 `json:"activeSummaries"`
	PendingFolds              int                 `json:"pendingFolds"`
	OfferNoticesActive        int                 `json:"offerNoticesActive"`
	MaxOfferNoticeBytes       int                 `json:"maxOfferNoticeBytes"`
	OfferBudgetBytes          int                 `json:"offerBudgetBytes"`
	OffersIssuedCount         int                 `json:"offersIssuedCount"`
	SubmittedBatchesApplied   int                 `json:"submittedBatchesApplied"`
	HistorySummaryCalls       int                 `json:"historySummaryCalls"`
	HistorySummaryFailures    int                 `json:"historySummaryFailures"`
	HistorySummaryFailureRate float64             `json:"historySummaryFailureRate"`
	OfferNotices              []OfferNoticeStatus `json:"offerNotices"`
}

type OfferNoticeStatus struct {
	Group       string  `json:"group"`
	Session     string  `json:"session"`
	Profile     string  `json:"profile"`
	Bytes       int     `json:"bytes"`
	NoticeCount int     `json:"noticeCount"`
	BudgetRatio float64 `json:"budgetRatio"`
}

type SessionMetrics struct {
	Session             string  `json:"session"`
	Group               string  `json:"group,omitempty"`
	Model               string  `json:"model,omitempty"`
	Requests            int     `json:"requests"`
	FullResends         int     `json:"fullResends"`
	ZeroCache           int     `json:"zeroCache"`
	UncachedTokens      int64   `json:"uncachedTokens"`
	CachedTokens        int64   `json:"cachedTokens"`
	CacheHitRate        float64 `json:"cacheHitRate"`
	EstimatedUSD        float64 `json:"estimatedUSD"`
	BustCount           int     `json:"bustCount"`
	BustWastedTokens    int64   `json:"bustWastedTokens"`
	FoldportSavedTokens int64   `json:"foldportSavedTokens"`
	LatestContextTokens int     `json:"latestContextTokens,omitempty"`
	LatestWindow        int     `json:"latestWindow,omitempty"`
	RetrieveCalls       int     `json:"retrieveCalls"`
	SearchCalls         int     `json:"searchCalls"`
	RefSearchCalls      int     `json:"refSearchCalls"`
	EarlyRetrieveCount  int     `json:"earlyRetrieveCount"`
	OffersIssued        int     `json:"offersIssued"`
}

type TimeBucket struct {
	Start           time.Time `json:"start"`
	Label           string    `json:"label"`
	MainRequests    int       `json:"mainRequests"`
	MainUncached    int64     `json:"mainUncached"`
	MainCached      int64     `json:"mainCached"`
	MainHitRate     float64   `json:"mainHitRate"`
	SideRequests    int       `json:"sideRequests"`
	SideUncached    int64     `json:"sideUncached"`
	BustCount       int       `json:"bustCount"`
	BustWasteTokens int64     `json:"bustWasteTokens"`
}

// EvalRun stores L2 offline replay benchmarks and L3 live cache/quality gates.
type EvalRun struct {
	ID         int64     `json:"id"`
	CreatedAt  time.Time `json:"createdAt"`
	Kind       string    `json:"kind"` // "l2_replay", "l3_cache_gate", "l3_quality"
	Suite      string    `json:"suite"`
	CommitSHA  string    `json:"commitSha,omitempty"`
	Status     string    `json:"status,omitempty"` // "pass", "fail", "insufficient_data", "missing-report", "invalid-experiment"
	Passed     bool      `json:"passed"`
	Score      float64   `json:"score"`
	Summary    string    `json:"summary"`
	DetailsRaw string    `json:"detailsJson,omitempty"`
}

// SnapshotSummary is a compact history entry from eval_snapshots.
type SnapshotSummary struct {
	ID            int64     `json:"id"`
	GeneratedAt   time.Time `json:"generatedAt"`
	Window        string    `json:"window"`
	HealthScore   int       `json:"healthScore"`
	HealthGrade   string    `json:"healthGrade"`
	CacheHitRate  float64   `json:"cacheHitRate"`
	BustCount     int       `json:"bustCount"`
	MainSpendUSD  float64   `json:"mainSpendUSD"`
	SideSpendUSD  float64   `json:"sideSpendUSD"`
	NetROIUSD     float64   `json:"netROIUSD"`
}
