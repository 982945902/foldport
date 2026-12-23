// Package pluginrt assembles a profile's services, endpoints, kernels and graphs.
package pluginrt

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"foldport/internal/provider"
	"foldport/internal/storagecfg"
	"foldport/internal/tickets"
	"foldport/internal/workflow"
)

const APIVersion = 1

// LocalRequest limits private endpoints to direct loopback clients.
func LocalRequest(r *http.Request) bool {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	host := r.Host
	if name, _, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = name
	}
	return err == nil && net.ParseIP(remote).IsLoopback() &&
		(host == "localhost" || net.ParseIP(strings.Trim(host, "[]")).IsLoopback()) && r.Header.Get("Origin") == ""
}

type Plugin struct {
	ID           string
	API          int
	Requires     []string
	Optional     []string
	Provides     []string
	ConfigSchema json.RawMessage
	Setup        func(Host, json.RawMessage) error
}

type Kernel struct {
	Name        string
	Description string
	// WritesTurn serializes changes to the request relative to other turn kernels.
	WritesTurn bool
	ReadsTurn  bool
	Run        func(context.Context, *Call, json.RawMessage, workflow.Inputs) (json.RawMessage, error)
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Target      string          `json:"-"`
	Approval    string          `json:"x-foldport-approval,omitempty"`
	// Discover may narrow or hide the caller's copy of the declaration. Kernels enforce access.
	Discover func(*Call, *Tool) bool `json:"-"`
}

// Roots receive the caller's inputs. Output selects the value exported to the parent.
type Graph struct {
	Nodes  workflow.Graph `json:"nodes"`
	Output string         `json:"output"`
}

type Binding struct {
	Endpoint string `json:"endpoint"`
	Workflow string `json:"workflow,omitempty"`
}

type Route struct {
	Workflow string
	Profile  *Profile
	Provider string
	Relay    http.Handler
}

type Observer func(context.Context, Event)

type Event struct {
	Kind    string `json:"kind"`
	Profile string `json:"profile"`
	Group   string `json:"group,omitempty"`
	Session string `json:"session,omitempty"`
}

type Host interface {
	Kernel(Kernel) error
	Graph(string, Graph) error
	Tool(Tool) error
	Endpoint(string, func(Route) (http.Handler, error)) error
	Service(string) any
	Provide(string, any) error
	Observe(string, Observer) error
	OnReady(func(*Profile) error)
	OnDispose(func() error)
	Shared(string, func() (io.Closer, error)) (io.Closer, error)
	StateDir() string
	Groups() []string
	SQLiteGroups() map[string]storagecfg.SQLite
	Providers() *provider.Catalog
}

// Call belongs to one invocation. Private Go values never cross the external RPC boundary.
type Call struct {
	Session          string
	Group            string
	ExclusiveArchive bool
	Profile          string
	RequestID        string
	Header           http.Header
	Tickets          *tickets.Store
	mu               sync.RWMutex
	values           map[any]any
}

func (c *Call) Set(key, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.values == nil {
		c.values = make(map[any]any)
	}
	c.values[key] = value
}

func (c *Call) Get(key any) any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.values[key]
}

// Init installs private call state once, even when two graph roots start together.
func (c *Call) Init(key any, makeValue func() any) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value, exists := c.values[key]; exists {
		return value
	}
	if c.values == nil {
		c.values = make(map[any]any)
	}
	v := makeValue()
	c.values[key] = v
	return v
}

type callKey struct{}

func WithCall(ctx context.Context, call *Call) context.Context {
	return context.WithValue(ctx, callKey{}, call)
}

func FromContext(ctx context.Context) *Call {
	call, _ := ctx.Value(callKey{}).(*Call)
	return call
}

// HTTPError lets any kernel return the protocol status without writing a response.
type HTTPError struct {
	Status int
	Err    error
}

func (e *HTTPError) Error() string { return e.Err.Error() }
func (e *HTTPError) Unwrap() error { return e.Err }

func Errorf(status int, format string, args ...any) error {
	return &HTTPError{Status: status, Err: fmt.Errorf(format, args...)}
}
