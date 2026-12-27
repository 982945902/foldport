package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	folds "foldport/internal/history"
)

const (
	priceRefreshInterval = time.Minute
	maxPriceFileBytes    = 16 << 20
	maxPriceGroupMembers = 512
)

type priceConfig struct {
	CachedInputRatio  *float64            `json:"cached_input_price_ratio,omitempty"`
	CachedInputRatios map[string]*float64 `json:"cached_input_price_ratios,omitempty"`
}

type cachePrices struct {
	fallback  *float64
	overrides map[string]float64
	published atomic.Pointer[publishedPrices]
}

func newCachePrices(cfg priceConfig) (*cachePrices, error) {
	prices := &cachePrices{fallback: cfg.CachedInputRatio, overrides: make(map[string]float64, len(cfg.CachedInputRatios))}
	if prices.fallback != nil && !validCacheRatio(*prices.fallback) {
		return nil, errors.New("cached_input_price_ratio must be between zero and one")
	}
	for name, ratio := range cfg.CachedInputRatios {
		key := priceKey(name)
		if key == "" || ratio == nil || !validCacheRatio(*ratio) {
			return nil, fmt.Errorf("invalid cached_input_price_ratios entry %q", name)
		}
		if _, exists := prices.overrides[key]; exists {
			return nil, fmt.Errorf("duplicate cached_input_price_ratios entry %q", key)
		}
		prices.overrides[key] = *ratio
	}
	return prices, nil
}

func priceHome(env, fallback string) string {
	if dir := os.Getenv(env); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, fallback)
	}
	return ""
}

func (p *cachePrices) watch() func() error {
	cache := priceHome("XDG_CACHE_HOME", ".cache")
	config := priceHome("XDG_CONFIG_HOME", ".config")
	if cache == "" || config == "" {
		return func() error { return nil }
	}
	catalog := filepath.Join(cache, "magpie", "models.json")
	groups := filepath.Join(config, "magpie", "providers.json")
	p.refresh(catalog, groups)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(priceRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.refresh(catalog, groups)
			case <-stop:
				return
			}
		}
	}()
	return func() error {
		close(stop)
		<-done
		return nil
	}
}

func (p *cachePrices) refresh(catalogPath, groupPath string) {
	catalogInfo, _ := os.Stat(catalogPath)
	groupInfo, _ := os.Stat(groupPath)
	var live publishedPrices
	previous := p.published.Load()
	if previous != nil {
		live = *previous
	}
	catalogChanged := previous == nil || !samePriceFile(live.catalogInfo, catalogInfo)
	groupsChanged := previous == nil || !samePriceFile(live.groupInfo, groupInfo)
	if !catalogChanged && !groupsChanged {
		return
	}
	if catalogChanged {
		live.readCatalog(catalogPath, catalogInfo)
	}
	if groupsChanged {
		live.readGroups(groupPath, groupInfo)
	}
	live.groupPrices = nil
	groupPrices := make(map[string]folds.CachePrice, len(live.groups))
	for id := range live.groups {
		remaining := maxPriceGroupMembers
		groupPrices[id] = p.groupPrice(&live, "group", id, nil, &remaining)
	}
	live.groupPrices = groupPrices
	p.published.Store(&live)
}

func samePriceFile(previous, current os.FileInfo) bool {
	if previous == nil || current == nil {
		return previous == current
	}
	return previous.Size() == current.Size() && previous.ModTime().Equal(current.ModTime()) && os.SameFile(previous, current)
}

func (p *cachePrices) resolve(model string) folds.CachePrice {
	model = priceKey(model)
	price := unknownCachePrice("unknown")
	if live := p.published.Load(); live != nil {
		price = p.routePrice(live, model, nil, nil)
	} else if price, ok := p.modelOverride(model); ok {
		return price
	}
	if !price.Known && p.fallback != nil {
		return knownCachePrice(*p.fallback, "configured_fallback")
	}
	return price
}

func priceKey(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func knownCachePrice(ratio float64, source string) folds.CachePrice {
	return folds.CachePrice{Ratio: ratio, Source: source, Known: true}
}

func unknownCachePrice(source string) folds.CachePrice {
	return folds.CachePrice{Source: source}
}

func validCacheRatio(ratio float64) bool { return ratio >= 0 && ratio <= 1 }
func sameCacheRatio(a, b float64) bool { return math.Abs(a-b) <= 1e-9 }

var magpieAliasSeparators = strings.NewReplacer(".", "-", " ", "-", "_", "-")

// Magpie group names can omit the GPT prefix or use hyphens in version numbers.
// Exact IDs take precedence over aliases, which can be shared by distinct IDs.
func magpiePriceAlias(name string) string {
	name = strings.TrimPrefix(name, "auto-")
	name = strings.TrimPrefix(name, "gpt-")
	return magpieAliasSeparators.Replace(name)
}

type publishedGroup struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Members []string `json:"members"`
	Off     []string `json:"off"`
}

type publishedPrices struct {
	rates            map[string]folds.CachePrice
	groups           map[string][]string
	groupPrices      map[string]folds.CachePrice
	groupAliases     map[string]string
	openAIAliases    map[string]string
	groupsAvailable  bool
	catalogInfo      os.FileInfo
	groupInfo        os.FileInfo
}

type publishedCost struct {
	Input     *float64        `json:"input"`
	CacheRead *float64        `json:"cache_read"`
	Tiers     []publishedCost `json:"tiers"`
}

func (c publishedCost) cacheRatio() (float64, bool) {
	if c.Input == nil || *c.Input <= 0 || c.CacheRead == nil {
		return 0, false
	}
	ratio := *c.CacheRead / *c.Input
	if !validCacheRatio(ratio) {
		return 0, false
	}
	for _, tier := range c.Tiers {
		if r, ok := tier.cacheRatio(); !ok || !sameCacheRatio(ratio, r) {
			return 0, false
		}
	}
	return ratio, true
}

func readPriceFile(path string, info os.FileInfo, target any) error {
	if info == nil || !info.Mode().IsRegular() || info.Size() > maxPriceFileBytes {
		return errors.New("invalid price file size or type")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxPriceFileBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxPriceFileBytes {
		return errors.New("price file exceeds size limit")
	}
	return json.Unmarshal(data, target)
}

func recordPriceAlias(index map[string]string, alias, id string) {
	if alias == "" {
		return
	}
	if previous, ok := index[alias]; ok && previous != id {
		index[alias] = ""
		return
	}
	index[alias] = id
}

func (live *publishedPrices) readCatalog(path string, info os.FileInfo) {
	live.catalogInfo = info
	live.rates = make(map[string]folds.CachePrice)
	live.openAIAliases = make(map[string]string)
	var catalog map[string]struct {
		Models map[string]struct {
			Cost publishedCost `json:"cost"`
		} `json:"models"`
	}
	if readPriceFile(path, info, &catalog) == nil {
		for provider, entry := range catalog {
			provider = priceKey(provider)
			for model, entry := range entry.Models {
				key := provider + "/" + priceKey(model)
				if entry.Cost.Input != nil || entry.Cost.CacheRead != nil {
					price := unknownCachePrice("magpie_catalog_unpriced")
					if ratio, ok := entry.Cost.cacheRatio(); ok {
						price = knownCachePrice(ratio, "magpie_catalog:"+provider)
					}
					live.rates[key] = price
				}
				if provider == "openai" {
					recordPriceAlias(live.openAIAliases, magpiePriceAlias(priceKey(model)), key)
				}
			}
		}
	}
}

func (live *publishedPrices) readGroups(path string, info os.FileInfo) {
	live.groupInfo = info
	live.groups = make(map[string][]string)
	live.groupAliases = make(map[string]string)
	live.groupsAvailable = false
	// Decode only routing metadata. Provider account credentials are outside
	// the schema and never retained or logged.
	var routing struct {
		Groups []publishedGroup `json:"groups"`
	}
	if readPriceFile(path, info, &routing) == nil {
		live.groupsAvailable = routing.Groups != nil
		for _, group := range routing.Groups {
			id := priceKey(group.ID)
			if id == "" {
				continue
			}
			members := make([]string, 0, len(group.Members))
			for _, member := range group.Members {
				if !slices.Contains(group.Off, member) {
					members = append(members, priceKey(member))
				}
			}
			if _, exists := live.groups[id]; exists {
				members = nil
			}
			live.groups[id] = members
			recordPriceAlias(live.groupAliases, magpiePriceAlias(id), id)
			recordPriceAlias(live.groupAliases, magpiePriceAlias(priceKey(group.Name)), id)
		}
	}
}

func (p *cachePrices) modelOverride(route string) (folds.CachePrice, bool) {
	if ratio, ok := p.overrides[route]; ok {
		return knownCachePrice(ratio, "configured_model"), true
	}
	if account, model, ok := strings.Cut(route, "/"); ok && account != "group" && account != "auto" {
		if ratio, ok := p.overrides[model]; ok {
			return knownCachePrice(ratio, "configured_model"), true
		}
	}
	return folds.CachePrice{}, false
}

func (p *cachePrices) routePrice(live *publishedPrices, route string, parents []string, remaining *int) folds.CachePrice {
	if price, ok := p.modelOverride(route); ok {
		return price
	}
	account, model, qualified := strings.Cut(route, "/")
	if !qualified {
		return live.openAIReference(route, false)
	}
	if account == "group" || account == "auto" {
		return p.groupPrice(live, account, model, parents, remaining)
	}
	if price, ok := live.rates[route]; ok {
		return price
	}
	base := account
	if end := strings.IndexAny(account, "@#"); end >= 0 {
		base = account[:end]
		if price, ok := live.rates[base+"/"+model]; ok {
			return price
		}
	}
	// Subscription routes do not publish per-token rates. Where available,
	// the OpenAI catalog supplies a separately attributed model reference.
	if base == "codex" || base == "chatgpt-api" {
		return live.openAIReference(model, false)
	}
	return unknownCachePrice("unknown")
}

func (live *publishedPrices) openAIReference(model string, alias bool) folds.CachePrice {
	key := "openai/" + model
	if alias {
		var ok bool
		key, ok = live.openAIAliases[magpiePriceAlias(model)]
		if ok && key == "" {
			return unknownCachePrice("ambiguous_model_alias")
		}
	}
	if price, ok := live.rates[key]; ok {
		if price.Known {
			price.Source = "magpie_catalog_reference:openai"
		}
		return price
	}
	return unknownCachePrice("unknown")
}

func (p *cachePrices) groupPrice(live *publishedPrices, account, id string, parents []string, remaining *int) folds.CachePrice {
	if ratio, ok := p.overrides[id]; ok {
		return knownCachePrice(ratio, "configured_model")
	}
	if !live.groupsAvailable {
		return unknownCachePrice("magpie_groups_unavailable")
	}
	members, exact := live.groups[id]
	if !exact {
		// Magpie's generated auto IDs can appear as nested group members,
		// even when there is no custom group with that exact ID.
		if account == "auto" || len(parents) == 0 || !strings.HasPrefix(id, "auto-") {
			if resolved, ok := live.groupAliases[magpiePriceAlias(id)]; ok {
				if resolved == "" {
					return unknownCachePrice("ambiguous_group_alias")
				}
				id, members, exact = resolved, live.groups[resolved], true
			}
		}
		if !exact {
			if account == "auto" || strings.HasPrefix(id, "auto-") {
				return live.openAIReference(id, true)
			}
			return unknownCachePrice("unknown")
		}
	}
	if price, ok := p.modelOverride("group/"+id); ok {
		return price
	}
	if remaining == nil {
		return live.groupPrices[id]
	}
	if len(parents) >= 16 || slices.Contains(parents, id) {
		return unknownCachePrice("ambiguous_group_route")
	}
	parents = append(parents, id)
	price := unknownCachePrice("unknown")
	for _, member := range members {
		if *remaining <= 0 {
			return unknownCachePrice("magpie_group_route_too_large")
		}
		*remaining -= 1
		next := p.routePrice(live, member, parents, remaining)
		if !next.Known {
			return next
		}
		if price.Known && !sameCacheRatio(price.Ratio, next.Ratio) {
			return unknownCachePrice("ambiguous_group_price")
		}
		if price.Known && price.Source != next.Source {
			price.Source = "magpie_group_consensus"
		} else {
			price = next
		}
	}
	return price
}
