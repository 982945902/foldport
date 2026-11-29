// Package gateway builds a serving generation from profile and plugin configuration.
package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
)

type Config struct {
	Upstream       string             `json:"upstream"`
	DefaultProfile string             `json:"default_profile"`
	StorageGroups  []string           `json:"storage_groups"`
	DefaultGroup   string             `json:"default_storage_group,omitempty"`
	Profiles       map[string]Profile `json:"profiles"`
}

type Profile struct {
	Plugins []PluginSpec `json:"plugins,omitempty"`
}

type PluginSpec struct {
	Use    string          `json:"use"`
	Config json.RawMessage `json:"config,omitempty"`
}

// Factory contributes routes or capabilities to one profile. Instances live until
// every request using this generation has returned, including streaming requests.
type Factory func(*Mount, json.RawMessage) (io.Closer, error)
type Registry map[string]Factory

type Mount struct {
	Name       string
	StateDir   string
	Groups     []string
	generation *generation
	Relay      http.Handler
	mux        *http.ServeMux
	values     map[string]any
	ready      []func() error
}

func (m *Mount) Handle(pattern string, handler http.Handler) (err error) {
	// ServeMux reports an invalid or conflicting pattern by panicking at registration.
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("route %q: %v", pattern, v)
		}
	}()
	m.mux.Handle(pattern, handler)
	return nil
}

func (m *Mount) Provide(name string, value any) error {
	if _, ok := m.values[name]; ok {
		return fmt.Errorf("duplicate capability %q", name)
	}
	m.values[name] = value
	return nil
}

func (m *Mount) Lookup(name string) any { return m.values[name] }

// Shared opens a resource once per configuration generation across all profiles.
// Factories may call it only while building the generation.
func (m *Mount) Shared(key string, open func() (io.Closer, error)) (io.Closer, error) {
	if v := m.generation.resources[key]; v != nil {
		return v, nil
	}
	v, err := open()
	if err != nil {
		return nil, err
	}
	m.generation.resources[key] = v
	m.generation.closers = append(m.generation.closers, v)
	return v, nil
}

// OnReady resolves dependencies after every plugin has contributed its capabilities.
func (m *Mount) OnReady(f func() error) { m.ready = append(m.ready, f) }

func Decode(data []byte, value any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("expected a single JSON value")
	}
	return nil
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
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				log.Printf("upstream %s: %v", target.Host, err)
				http.Error(w, "upstream unavailable", http.StatusBadGateway)
			}
		},
	}, nil
}

func build(path, stateDir string, factories Registry) (_ *generation, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := Decode(data, &c); err != nil {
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
	g := &generation{profiles: make(map[string]*Mount), defaultProfile: c.DefaultProfile, groups: groups, defaultGroup: c.DefaultGroup, resources: make(map[string]io.Closer)}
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
		p := c.Profiles[name]
		m := &Mount{Name: name, StateDir: stateDir, Groups: c.StorageGroups, generation: g, Relay: relay, mux: http.NewServeMux(), values: make(map[string]any)}
		for _, spec := range p.Plugins {
			factory := factories[spec.Use]
			if factory == nil {
				return nil, fmt.Errorf("profile %s: unknown plugin %q", name, spec.Use)
			}
			if len(spec.Config) == 0 {
				spec.Config = json.RawMessage(`{}`)
			}
			closer, err := factory(m, spec.Config)
			if closer != nil {
				g.closers = append(g.closers, closer)
			}
			if err != nil {
				return nil, fmt.Errorf("profile %s, plugin %s: %w", name, spec.Use, err)
			}
		}
		for _, check := range m.ready {
			if err := check(); err != nil {
				return nil, fmt.Errorf("profile %s: %w", name, err)
			}
		}
		g.profiles[name] = m
	}
	return g, nil
}
