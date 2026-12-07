package eval

import "strings"

// ModelRates holds per-1M-token USD rates for approximate cost accounting.
type ModelRates struct {
	InputPerM      float64
	CachedReadPerM float64
	OutputPerM     float64
}

var defaultRates = ModelRates{
	InputPerM:      2.00,
	CachedReadPerM: 0.20,
	OutputPerM:     8.00,
}

func ratesForModel(model string) ModelRates {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "gpt-6.2-sol"), strings.Contains(m, "gpt-6.2"):
		return ModelRates{InputPerM: 2.00, CachedReadPerM: 0.20, OutputPerM: 12.00}
	case strings.Contains(m, "gpt-6-luna"), strings.Contains(m, "luna"):
		return ModelRates{InputPerM: 1.25, CachedReadPerM: 0.125, OutputPerM: 10.00}
	case strings.Contains(m, "glm-5"):
		return ModelRates{InputPerM: 0.60, CachedReadPerM: 0.10, OutputPerM: 2.20}
	case strings.Contains(m, "deepseek"):
		return ModelRates{InputPerM: 0.28, CachedReadPerM: 0.028, OutputPerM: 0.42}
	case strings.Contains(m, "oxygen"), strings.Contains(m, "laya"), strings.Contains(m, "4b"), strings.Contains(m, "foldport-summary"), strings.Contains(m, "jev"):
		return ModelRates{InputPerM: 0.10, CachedReadPerM: 0.02, OutputPerM: 0.30}
	default:
		return defaultRates
	}
}

func estimateCostUSD(model string, uncachedIn, cachedRead, output int64) float64 {
	r := ratesForModel(model)
	return (float64(uncachedIn)*r.InputPerM +
		float64(cachedRead)*r.CachedReadPerM +
		float64(output)*r.OutputPerM) / 1_000_000.0
}

func estimateUncachedDeltaUSD(model string, tokens int64) float64 {
	if tokens <= 0 {
		return 0
	}
	r := ratesForModel(model)
	// A cache bust forces tokens that should have been cached reads to be billed as uncached input.
	delta := r.InputPerM - r.CachedReadPerM
	if delta < 0 {
		delta = r.InputPerM
	}
	return float64(tokens) * delta / 1_000_000.0
}

func estimateSavedTokensUSD(tokens int64) float64 {
	if tokens <= 0 {
		return 0
	}
	// Saved tokens in replay predominantly avoid cached-read cost, while first-saved avoids uncached cost.
	// Use cached-read rate as conservative lower bound for replay savings and input rate for first savings elsewhere.
	return float64(tokens) * defaultRates.CachedReadPerM / 1_000_000.0
}
