// Package gateway builds a serving generation from profile and plugin configuration.
package gateway

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"foldport/internal/external"
	"foldport/internal/frame"
	"foldport/internal/pluginrt"
	"foldport/internal/promptstats"
	"foldport/internal/storagecfg"
)

type Config struct {
	Upstream       string                         `json:"upstream"`
	DefaultProfile string                         `json:"default_profile"`
	StorageGroups  []string                       `json:"storage_groups"`
	DefaultGroup   string                         `json:"default_storage_group,omitempty"`
	SQLiteOptions  map[string]storagecfg.SQLite   `json:"sqlite,omitempty"`
	Profiles       map[string]pluginrt.Definition `json:"profiles"`
	Extensions     []string                       `json:"extensions,omitempty"`
}

// All profiles and generations share the relay's keep-alive pool. Bursts to
// the same model server would otherwise retain only two idle connections.
var relayTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 128
	return t
}()

func NewRelay(address string) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(address)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, errors.New("upstream must be an absolute HTTP(S) base URL")
	}
	return &httputil.ReverseProxy{
		Transport: relayTransport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			for k := range r.Out.Header {
				if strings.HasPrefix(strings.ToLower(k), "x-foldport-") {
					r.Out.Header.Del(k)
				}
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del(frame.SummaryStatusHeader)
			r.Header.Del("X-Foldport-Ticket")
			promptstats.ObserveResponse(r)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				log.Printf("upstream %s: %v", target.Host, err)
				http.Error(w, "upstream unavailable", http.StatusBadGateway)
			}
		},
	}, nil
}

func build(path, stateDir string, builtins pluginrt.Registry) (_ *generation, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := pluginrt.Decode(data, &c); err != nil {
		return nil, err
	}
	if _, ok := c.Profiles[c.DefaultProfile]; !ok {
		return nil, fmt.Errorf("unknown default profile %q", c.DefaultProfile)
	}
	relay, err := NewRelay(c.Upstream)
	if err != nil {
		return nil, err
	}
	if c.StorageGroups == nil {
		c.StorageGroups = []string{"default"}
	}
	groups, err := validateGroups(c.StorageGroups, c.DefaultGroup)
	if err != nil {
		return nil, err
	}
	for group, options := range c.SQLiteOptions {
		if !groups[group] {
			return nil, fmt.Errorf("sqlite options for unknown storage group %q", group)
		}
		if err := options.Validate(); err != nil {
			return nil, fmt.Errorf("sqlite options for %q: %w", group, err)
		}
	}
	registry := make(pluginrt.Registry, len(builtins)+len(c.Extensions))
	for name, p := range builtins {
		registry[name] = p
	}
	for _, manifest := range c.Extensions {
		if manifest == "" {
			return nil, errors.New("empty external plugin manifest")
		}
		if !filepath.IsAbs(manifest) {
			manifest = filepath.Join(filepath.Dir(path), manifest)
		}
		p, err := external.Load(manifest)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", manifest, err)
		}
		if _, exists := registry[p.ID]; exists {
			return nil, fmt.Errorf("duplicate plugin id %q", p.ID)
		}
		registry[p.ID] = p
	}
	g := &generation{
		profiles: make(map[string]*pluginrt.Profile), defaultProfile: c.DefaultProfile,
		groups: groups, defaultGroup: c.DefaultGroup,
		resources: pluginrt.Resources{Directory: stateDir, GroupNames: c.StorageGroups, SQLiteOptions: c.SQLiteOptions},
	}
	defer func() {
		if err != nil {
			g.close()
		}
	}()
	names := make([]string, 0, len(c.Profiles))
	for name := range c.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\r\n\x00") {
			return nil, fmt.Errorf("invalid profile name %q", name)
		}
		mounted, err := pluginrt.Assemble(name, c.Profiles[name], registry, &g.resources, relay)
		if err != nil {
			return nil, fmt.Errorf("profile %s: %w", name, err)
		}
		g.profiles[name] = mounted
	}
	return g, nil
}
