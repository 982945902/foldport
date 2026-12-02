package pluginrt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"foldport/internal/provider"
	"foldport/internal/storagecfg"
	"foldport/internal/workflow"
)

type Spec struct {
	Use    string          `json:"use"`
	Config json.RawMessage `json:"config,omitempty"`
}

type Definition struct {
	Provider  string             `json:"provider,omitempty"`
	Plugins   []Spec             `json:"plugins"`
	Workflows map[string]Graph   `json:"workflows,omitempty"`
	Routes    map[string]Binding `json:"routes"`
}

type Registry map[string]Plugin

type Resources struct {
	Directory     string
	GroupNames    []string
	SQLiteOptions map[string]storagecfg.SQLite
	Providers     *provider.Catalog
	shared        map[string]io.Closer
	closers       []func() error
}

// LookupShared reads a resource from an assembled generation.
func (r *Resources) LookupShared(plugin, key string) io.Closer {
	return r.shared[plugin+"/"+key]
}

func (r *Resources) Close() {
	for i := len(r.closers) - 1; i >= 0; i-- {
		if err := guarded(r.closers[i]); err != nil {
			log.Printf("plugin shutdown: %v", err)
		}
	}
	r.closers = nil
}

// Isolate plugin callbacks during assembly, observation and retirement. A bad
// candidate releases its resources and leaves the current generation serving.
func guarded(fn func() error) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("plugin panic: %v", cause)
		}
	}()
	return fn()
}

type Profile struct {
	name       string
	mux        *http.ServeMux
	kernels    map[string]Kernel
	graphs     map[string]Graph
	tools      map[string]Tool
	toolList   []Tool
	endpoints  map[string]func(Route) (http.Handler, error)
	validators map[string]*valueSchema
	services   map[string]any
	observers  map[string][]Observer
	ready      []func(*Profile) error
	operations workflow.Registry
}

// A registrar exists only while one plugin is contributing to a candidate generation.
type registrar struct {
	p         *Profile
	plugin    Plugin
	resources *Resources
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var toolPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func Decode(data []byte, into any) error {
	if len(data) == 0 {
		data = []byte(`{}`)
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func register[T any](m map[string]T, name string, value T) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("invalid registration name %q", name)
	}
	if _, ok := m[name]; ok {
		return fmt.Errorf("duplicate registration %q", name)
	}
	m[name] = value
	return nil
}

func (h *registrar) Kernel(k Kernel) error {
	if k.Run == nil {
		return fmt.Errorf("kernel %q has no implementation", k.Name)
	}
	return register(h.p.kernels, k.Name, k)
}
func (h *registrar) Graph(name string, g Graph) error { return register(h.p.graphs, name, g) }
func (h *registrar) Tool(t Tool) error {
	var schema map[string]any
	if !toolPattern.MatchString(t.Name) || t.Description == "" || !namePattern.MatchString(t.Target) || json.Unmarshal(t.InputSchema, &schema) != nil || schema["type"] != "object" {
		return fmt.Errorf("invalid tool declaration %q", t.Name)
	}
	if t.Approval != "" && t.Approval != "read" && t.Approval != "write" && t.Approval != "exec" {
		return fmt.Errorf("invalid approval for tool %q", t.Name)
	}
	compiled, err := compileSchema(t.InputSchema)
	if err != nil {
		return fmt.Errorf("tool %s inputSchema: %w", t.Name, err)
	}
	if h.p.validators == nil {
		h.p.validators = make(map[string]*valueSchema)
	}
	h.p.validators[t.Name] = compiled
	return register(h.p.tools, t.Name, t)
}
func (h *registrar) Endpoint(name string, f func(Route) (http.Handler, error)) error {
	if f == nil {
		return fmt.Errorf("nil endpoint %q", name)
	}
	return register(h.p.endpoints, name, f)
}
func (h *registrar) Service(name string) any {
	if slices.Contains(h.plugin.Requires, name) || slices.Contains(h.plugin.Optional, name) || slices.Contains(h.plugin.Provides, name) {
		return h.p.services[name]
	}
	return nil
}
func (h *registrar) Provide(name string, value any) error {
	if value == nil || !slices.Contains(h.plugin.Provides, name) {
		return fmt.Errorf("undeclared or empty service %q", name)
	}
	return register(h.p.services, name, value)
}
func (h *registrar) Observe(kind string, fn Observer) error {
	switch kind {
	case "profile.start", "profile.stop", "request.start", "request.end":
	default:
		return fmt.Errorf("unknown lifecycle event %q", kind)
	}
	if fn == nil {
		return errors.New("nil lifecycle observer")
	}
	h.p.observers[kind] = append(h.p.observers[kind], fn)
	return nil
}
func (h *registrar) OnDispose(fn func() error)       { h.resources.closers = append(h.resources.closers, fn) }
func (h *registrar) OnReady(fn func(*Profile) error) { h.p.ready = append(h.p.ready, fn) }
func (h *registrar) Shared(key string, open func() (io.Closer, error)) (io.Closer, error) {
	r := h.resources
	if r.shared == nil {
		r.shared = make(map[string]io.Closer)
	}
	key = h.plugin.ID + "/" + key
	if value := r.shared[key]; value != nil {
		return value, nil
	}
	value, err := open()
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, errors.New("shared resource is nil")
	}
	r.shared[key] = value
	h.OnDispose(value.Close)
	return value, nil
}
func (h *registrar) StateDir() string { return h.resources.Directory }
func (h *registrar) Groups() []string { return slices.Clone(h.resources.GroupNames) }
func (h *registrar) SQLiteGroups() map[string]storagecfg.SQLite {
	return maps.Clone(h.resources.SQLiteOptions)
}
func (h *registrar) Providers() *provider.Catalog { return h.resources.Providers }

func (p *Profile) Tools() []Tool                 { return slices.Clone(p.toolList) }
func (p *Profile) Tool(name string) (Tool, bool) { t, ok := p.tools[name]; return t, ok }
func (p *Profile) Notify(ctx context.Context, kind string, c *Call) {
	if len(p.observers[kind]) == 0 {
		return
	}
	e := Event{Kind: kind, Profile: p.name}
	if c != nil {
		e.Group, e.Session = c.Group, c.Session
	}
	for _, fn := range p.observers[kind] {
		if err := guarded(func() error { fn(ctx, e); return nil }); err != nil {
			log.Printf("profile %s event %s: %v", p.name, kind, err)
		}
	}
}
func (p *Profile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := FromContext(r.Context())
	p.Notify(r.Context(), "request.start", c)
	defer p.Notify(r.Context(), "request.end", c)
	p.mux.ServeHTTP(w, r)
}

func Assemble(name string, def Definition, registry Registry, resources *Resources, relay http.Handler) (*Profile, error) {
	p := &Profile{
		name: name, mux: http.NewServeMux(), kernels: make(map[string]Kernel), graphs: make(map[string]Graph),
		tools: make(map[string]Tool), endpoints: make(map[string]func(Route) (http.Handler, error)),
		services: make(map[string]any), observers: make(map[string][]Observer),
	}
	if len(def.Routes) == 0 {
		return nil, errors.New("profile requires explicit routes")
	}
	providers := map[string]string{}
	pending := make(map[string]bool, len(def.Plugins))
	for _, s := range def.Plugins {
		d, ok := registry[s.Use]
		if !ok || d.ID != s.Use || d.API != APIVersion || d.Setup == nil {
			return nil, fmt.Errorf("unavailable plugin or API version %q", s.Use)
		}
		if pending[d.ID] {
			return nil, fmt.Errorf("duplicate plugin %q", d.ID)
		}
		pending[d.ID] = true
		for _, key := range d.Provides {
			if before := providers[key]; before != "" {
				return nil, fmt.Errorf("service %s provided by %s and %s", key, before, d.ID)
			}
			providers[key] = d.ID
		}
	}
	for len(pending) > 0 {
		before := len(pending)
		for _, s := range def.Plugins {
			if !pending[s.Use] {
				continue
			}
			d := registry[s.Use]
			blocked := false
			for _, k := range d.Requires {
				if providers[k] == "" {
					return nil, fmt.Errorf("plugin %s requires service %s", d.ID, k)
				}
				blocked = blocked || p.services[k] == nil
			}
			for _, k := range d.Optional {
				blocked = blocked || (providers[k] != "" && p.services[k] == nil)
			}
			if blocked {
				continue
			}
			cfg := s.Config
			if len(cfg) == 0 {
				cfg = json.RawMessage(`{}`)
			}
			if len(d.ConfigSchema) > 0 {
				schema, err := compileSchema(d.ConfigSchema)
				if err != nil {
					return nil, fmt.Errorf("plugin %s configSchema: %w", d.ID, err)
				}
				if err := validateJSON(schema, cfg); err != nil {
					return nil, fmt.Errorf("plugin %s config: %w", d.ID, err)
				}
			}
			h := &registrar{p: p, plugin: d, resources: resources}
			if err := guarded(func() error { return d.Setup(h, cfg) }); err != nil {
				return nil, fmt.Errorf("plugin %s: %w", d.ID, err)
			}
			for _, key := range d.Provides {
				if p.services[key] == nil {
					return nil, fmt.Errorf("plugin %s did not publish %s", d.ID, key)
				}
			}
			delete(pending, d.ID)
		}
		if len(pending) == before {
			names := make([]string, 0, len(pending))
			for n := range pending {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("plugin service dependency cycle: %s", strings.Join(names, ", "))
		}
	}
	for n, g := range def.Workflows {
		if err := register(p.graphs, n, g); err != nil {
			return nil, err
		}
	}
	if err := p.compile(); err != nil {
		return nil, err
	}
	for _, f := range p.ready {
		if err := guarded(func() error { return f(p) }); err != nil {
			return nil, err
		}
	}
	p.ready = nil
	for _, t := range p.tools {
		if _, ok := p.operations[t.Target]; !ok {
			return nil, fmt.Errorf("tool %s: unknown target %s", t.Name, t.Target)
		}
		p.toolList = append(p.toolList, t)
	}
	slices.SortFunc(p.toolList, func(a, b Tool) int { return strings.Compare(a.Name, b.Name) })
	for pattern, b := range def.Routes {
		factory := p.endpoints[b.Endpoint]
		if factory == nil {
			return nil, fmt.Errorf("route %s: unavailable endpoint %q", pattern, b.Endpoint)
		}
		if b.Workflow != "" {
			if _, ok := p.graphs[b.Workflow]; !ok {
				return nil, fmt.Errorf("route %s: unknown workflow %q", pattern, b.Workflow)
			}
		}
		h, err := factory(Route{Workflow: b.Workflow, Profile: p, Provider: def.Provider, Relay: relay})
		if err != nil {
			return nil, fmt.Errorf("route %s: %w", pattern, err)
		}
		if err := mount(p.mux, pattern, h); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func mount(mux *http.ServeMux, pattern string, h http.Handler) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("invalid route %q: %v", pattern, v)
		}
	}()
	mux.Handle(pattern, h)
	return nil
}
