// Package provider resolves outbound connections once for a gateway generation.
package provider

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Protocol string

const (
	Relay     Protocol = "relay"
	Chat      Protocol = "chat"
	SystemOne Protocol = "system_one"
)

type Definition struct {
	BaseURL   string                      `json:"base_url"`
	Endpoints map[Protocol]EndpointConfig `json:"endpoints"`
}

type EndpointConfig struct {
	Path       string `json:"path,omitempty"`
	Auth       string `json:"auth,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	APIKeyFile string `json:"api_key_file,omitempty"`
}

type ModelConfig struct {
	Provider string   `json:"provider"`
	Endpoint Protocol `json:"endpoint"`
	Model    string   `json:"model"`
}

type endpoint struct {
	address string
	bearer  string
	err     error
}

type Catalog struct {
	endpoints map[string]map[Protocol]endpoint
	models    map[string]Model
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

func NewCatalog(defs map[string]Definition, models map[string]ModelConfig, stateDir string) (*Catalog, error) {
	c := &Catalog{
		endpoints: make(map[string]map[Protocol]endpoint, len(defs)),
		models:    make(map[string]Model, len(models)),
	}
	for name, d := range defs {
		base, err := parseURL(d.BaseURL, false)
		if err != nil || !namePattern.MatchString(name) || len(d.Endpoints) == 0 {
			return nil, fmt.Errorf("provider %q requires a valid name, base_url and endpoints", name)
		}
		endpoints := make(map[Protocol]endpoint, len(d.Endpoints))
		for protocol, cfg := range d.Endpoints {
			e, err := resolveEndpoint(base, protocol, cfg, stateDir)
			if err != nil {
				return nil, fmt.Errorf("provider %q endpoint %q: %w", name, protocol, err)
			}
			endpoints[protocol] = e
		}
		c.endpoints[name] = endpoints
	}
	for name, cfg := range models {
		if !namePattern.MatchString(name) || strings.TrimSpace(cfg.Model) == "" {
			return nil, fmt.Errorf("model %q requires a valid name and upstream model", name)
		}
		if cfg.Endpoint != Chat && cfg.Endpoint != SystemOne {
			return nil, fmt.Errorf("model %q requires a chat or system_one endpoint", name)
		}
		e, err := c.endpoint(cfg.Provider, cfg.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
		c.models[name] = Model{Provider: cfg.Provider, ID: cfg.Model, protocol: cfg.Endpoint, endpoint: e}
	}
	return c, nil
}

func parseURL(address string, allowQuery bool) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || !allowQuery && (u.RawQuery != "" || u.ForceQuery) {
		return nil, errors.New("expected an absolute HTTP(S) URL without credentials or fragment")
	}
	return u, nil
}

func resolveEndpoint(base *url.URL, protocol Protocol, cfg EndpointConfig, stateDir string) (endpoint, error) {
	if protocol == Relay {
		if cfg.Path != "" || cfg.Auth != "passthrough" || cfg.APIKeyEnv != "" || cfg.APIKeyFile != "" {
			return endpoint{}, errors.New("relay requires auth=passthrough and uses base_url with the original request path")
		}
		return endpoint{address: base.String()}, nil
	}
	if protocol != Chat && protocol != SystemOne {
		return endpoint{}, errors.New("unknown endpoint protocol")
	}
	path, err := url.Parse(cfg.Path)
	if err != nil || !strings.HasPrefix(cfg.Path, "/") || strings.HasPrefix(cfg.Path, "//") || path.IsAbs() || path.Host != "" || path.RawQuery != "" || path.ForceQuery || strings.Contains(cfg.Path, "#") {
		return endpoint{}, errors.New("path must start with / and contain only a URL path")
	}
	e := endpoint{address: strings.TrimRight(base.String(), "/") + path.EscapedPath()}
	switch {
	case cfg.Auth == "none" && cfg.APIKeyEnv == "" && cfg.APIKeyFile == "":
	case cfg.Auth == "" && cfg.APIKeyEnv != "" && cfg.APIKeyFile == "":
		e.bearer, e.err = envKey(cfg.APIKeyEnv)
	case cfg.Auth == "" && cfg.APIKeyEnv == "" && cfg.APIKeyFile != "":
		path := cfg.APIKeyFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(stateDir, path)
		}
		data, err := os.ReadFile(path)
		e.bearer = strings.TrimSpace(string(data))
		if err != nil || !validBearer(e.bearer) {
			e.err = fmt.Errorf("API key file %q is unreadable, empty or invalid", cfg.APIKeyFile)
		}
	default:
		return endpoint{}, errors.New("set exactly one of auth=none, api_key_env or api_key_file")
	}
	return e, nil
}

func envKey(name string) (string, error) {
	key := os.Getenv(name)
	if !validBearer(key) {
		return "", fmt.Errorf("API key environment variable %q is empty or invalid", name)
	}
	return key, nil
}

func validBearer(key string) bool {
	return strings.TrimSpace(key) != "" && !strings.ContainsAny(key, "\r\n\x00")
}

func (c *Catalog) endpoint(name string, protocol Protocol) (endpoint, error) {
	if c != nil {
		if endpoints, ok := c.endpoints[name]; ok {
			if e, ok := endpoints[protocol]; ok {
				return e, nil
			}
			return endpoint{}, fmt.Errorf("provider %q lacks endpoint %q", name, protocol)
		}
	}
	return endpoint{}, fmt.Errorf("unknown provider %q", name)
}

func (c *Catalog) RelayURL(name string) (string, error) {
	e, err := c.endpoint(name, Relay)
	return e.address, err
}

func (c *Catalog) Model(ref string, protocol Protocol) (Model, error) {
	if c != nil {
		if model, ok := c.models[ref]; ok {
			if model.protocol != protocol {
				return Model{}, fmt.Errorf("model_ref %q uses %q, expected %q", ref, model.protocol, protocol)
			}
			return model, nil
		}
	}
	return Model{}, fmt.Errorf("unknown model_ref %q", ref)
}
