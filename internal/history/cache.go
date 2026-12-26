package history

// CacheEconomics describes the latest provider measurements for a history
// stream. The cached price is relative to the price of fresh input.
type CacheEconomics struct {
	HitRate      float64
	RebuildShare float64
	CachedPrice  float64
}

// WithCacheEconomics supplies observations for below-pressure publication.
func (p Policy) WithCacheEconomics(cache CacheEconomics) Policy {
	p.cache = cache
	return p
}

func (p Policy) cachePaybackTooSlow(tokens, savings int) bool {
	c := p.cache
	if tokens <= 0 || savings <= 0 || savings >= tokens || c.HitRate <= 0 || c.RebuildShare <= 0 || c.CachedPrice >= 1 {
		return false
	}
	// The rewrite can only miss on retained input that would have hit.
	// Compare that extra charge with the first request's savings and four
	// subsequent requests at the observed mix of cached and fresh input.
	const paybackRequests = 5
	rebuild := float64(tokens-savings) * c.HitRate * c.RebuildShare * (1 - c.CachedPrice)
	saved := paybackRequests * float64(savings) * (1 - c.HitRate*(1-c.CachedPrice))
	return rebuild > saved
}
