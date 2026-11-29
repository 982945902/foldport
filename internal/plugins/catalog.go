// Package plugins registers the capabilities that a configuration may mount.
package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"foldport/internal/contextops"
	"foldport/internal/gateway"
	"foldport/internal/workflow"
)

func Registry() gateway.Registry {
	return gateway.Registry{
		"proxy":     gateway.Proxy,
		"archive":   mountArchive,
		"responses": mountResponses,
		"history":   mountHistory,
		"jev":       mountJev,
		"mcp":       mountMCP,
		"compress":  contextOperation("compress"),
		"search":    contextOperation("search"),
		"retrieve":  contextOperation("retrieve"),
		"expand":    contextOperation("expand"),
		"dag":       mountDAG,
	}
}

type bindings map[string]func(*contextops.Turn) workflow.Operation

func catalog(m *gateway.Mount) bindings {
	if v := m.Lookup("operations"); v != nil {
		return v.(bindings)
	}
	ops := make(bindings)
	if err := m.Provide("operations", ops); err != nil {
		panic(err)
	}
	return ops
}

func (b bindings) bind(t *contextops.Turn) workflow.Registry {
	ops := make(workflow.Registry, len(b))
	for name, factory := range b {
		ops[name] = factory(t)
	}
	return ops
}

func contextOperation(name string) gateway.Factory {
	return func(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
		var cfg struct {
			Defaults map[string]json.RawMessage `json:"defaults,omitempty"`
			Route    string                     `json:"route,omitempty"`
		}
		if err := gateway.Decode(raw, &cfg); err != nil {
			return nil, err
		}
		ops := catalog(m)
		if _, exists := ops[name]; exists {
			return nil, fmt.Errorf("duplicate operation %q", name)
		}
		ops[name] = func(t *contextops.Turn) workflow.Operation {
			op, ok := t.Operation(name)
			if !ok {
				panic("missing operation: " + name)
			}
			return withDefaults(op, cfg.Defaults)
		}
		var policy *archivePolicy
		m.OnReady(func() error {
			var ok bool
			policy, ok = m.Lookup(archiveKey).(*archivePolicy)
			if !ok {
				return fmt.Errorf("%s requires the archive plugin", name)
			}
			return nil
		})
		if cfg.Route != "" {
			if name == "compress" || !strings.HasPrefix(cfg.Route, "/") {
				return nil, errors.New("read routes require search, retrieve, or expand and an absolute path")
			}
			return nil, m.Handle("GET "+cfg.Route, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { readArchive(policy, name, w, r) }))
		}
		return nil, nil
	}
}
