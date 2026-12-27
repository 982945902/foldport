package history

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	folds "foldport/internal/history"
)

func checkCachePrice(t *testing.T, p *cachePrices, route string, want folds.CachePrice) {
	t.Helper()
	if got := p.resolve(route); got.Known != want.Known || got.Source != want.Source || !sameCacheRatio(got.Ratio, want.Ratio) {
		t.Errorf("%s = %+v, want %+v", route, got, want)
	}
}

func TestCachePricingRefresh(t *testing.T) {
	dir := t.TempDir()
	catalog, groups := filepath.Join(dir, "models.json"), filepath.Join(dir, "providers.json")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(groups, `{"groups":[
		{"id":"6.3-astra","members":["group/auto-gpt-6-3-astra","chatgpt-api/gpt-6.3-astra","unpriced/missing"],"off":["unpriced/missing"]},
		{"id":"disagreement","members":["codex/gpt-6.3-astra","another/gpt-6.3-astra"]},
		{"id":"account","members":["codex@account/gpt-6.3-astra"]},
		{"id":"conflict.one","members":["codex/gpt-6.3-astra"]},
		{"id":"conflict-one","members":["another/gpt-6.3-astra"]}
	]}`)
	write(catalog, `{
		"openai":{"models":{"gpt-6.3-astra":{"cost":{"input":8,"cache_read":0.4,"tiers":[{"input":16,"cache_read":0.8}]}}}},
		"another":{"models":{"gpt-6.3-astra":{"cost":{"input":8,"cache_read":2}}}}
	}`)
	var cfg struct{ priceConfig }
	if err := json.Unmarshal([]byte(`{"cached_input_price_ratios":{"Codex@Account/GPT-6.3-Astra":0}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	prices, err := newCachePrices(cfg.priceConfig)
	if err != nil {
		t.Fatal(err)
	}
	prices.refresh(catalog, groups)
	initial := prices.published.Load()
	prices.refresh(catalog, groups)
	if prices.published.Load() != initial {
		t.Fatal("unchanged price files replaced the published snapshot")
	}
	checkCachePrice(t, prices, "group/6.3-astra", knownCachePrice(.05, "magpie_catalog_reference:openai"))
	checkCachePrice(t, prices, "auto/gpt-6.3-astra", knownCachePrice(.05, "magpie_catalog_reference:openai"))
	checkCachePrice(t, prices, "group/disagreement", unknownCachePrice("ambiguous_group_price"))
	checkCachePrice(t, prices, "group/account", knownCachePrice(0, "configured_model"))
	checkCachePrice(t, prices, "group/conflict_one", unknownCachePrice("ambiguous_group_alias"))
	checkCachePrice(t, prices, "group/conflict-one", knownCachePrice(.25, "magpie_catalog:another"))
	write(catalog, `{"openai":{"models":{"gpt-6.3-astra":{"cost":{"input":8,"cache_read":0.8}}}}}`)
	prices.refresh(catalog, groups)
	checkCachePrice(t, prices, "group/6.3-astra", knownCachePrice(.1, "magpie_catalog_reference:openai"))
	write(catalog, `{"openai":{"models":{"gpt-6.3-astra":{"cost":{"input":8,"cache_read":0.8,"tiers":[{"input":16,"cache_read":8}]}}}}}`)
	prices.refresh(catalog, groups)
	checkCachePrice(t, prices, "group/6.3-astra", unknownCachePrice("magpie_catalog_unpriced"))
	write(catalog, `{"openai":`)
	prices.refresh(catalog, groups)
	checkCachePrice(t, prices, "group/6.3-astra", unknownCachePrice("unknown"))
	checkCachePrice(t, prices, "group/account", knownCachePrice(0, "configured_model"))
}

func TestCachePricingConfiguredFallback(t *testing.T) {
	fallback, model, account := .1, .03, .05
	prices, err := newCachePrices(priceConfig{
		CachedInputRatio:  &fallback,
		CachedInputRatios: map[string]*float64{"known-model": &model, "acct/known-model": &account},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkCachePrice(t, prices, "acct/known-model", knownCachePrice(.05, "configured_model"))
	checkCachePrice(t, prices, "other/known-model", knownCachePrice(.03, "configured_model"))
	checkCachePrice(t, prices, "other/missing", knownCachePrice(.1, "configured_fallback"))
}

func TestCachePricingLocalMagpie(t *testing.T) {
	if os.Getenv("FOLDPORT_TEST_MAGPIE_PRICES") == "" {
		t.Skip("set FOLDPORT_TEST_MAGPIE_PRICES to check local published Magpie prices")
	}
	prices, err := newCachePrices(priceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	stop := prices.watch()
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	for _, route := range []string{"group/6.3-astra", "group/6.2-sol", "codex/gpt-6-luna"} {
		price := prices.resolve(route)
		t.Logf("%s: ratio=%g known=%t source=%s", route, price.Ratio, price.Known, price.Source)
		if !price.Known {
			t.Errorf("no published price for %s", route)
		}
	}
}
