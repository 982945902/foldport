// Package plugins is the composition root for Foldport's built-in plugins.
package plugins

import (
	"foldport/internal/pluginrt"
	"foldport/internal/plugins/archive"
	"foldport/internal/plugins/excerpt"
	"foldport/internal/plugins/history"
	"foldport/internal/plugins/jev"
	"foldport/internal/plugins/mcp"
	"foldport/internal/plugins/planner"
	"foldport/internal/plugins/proxy"
	"foldport/internal/plugins/quiethistory"
	"foldport/internal/plugins/recall"
	"foldport/internal/plugins/responses"
	"foldport/internal/plugins/tooltrim"
	"foldport/internal/projection"
)

func Registry() pluginrt.Registry {
	builtins := [...]pluginrt.Plugin{
		proxy.Plugin, responses.Plugin, archive.Plugin, history.Plugin, jev.Plugin,
		projection.Plugin, excerpt.Plugin, recall.Search, recall.Retrieve, recall.Expand,
		recall.Rerank, recall.Shared, jev.AdaptiveHistory,
		planner.Plugin, mcp.Plugin, quiethistory.Plugin, tooltrim.Plugin,
	}
	registry := make(pluginrt.Registry, len(builtins))
	for _, p := range builtins {
		if _, exists := registry[p.ID]; exists {
			panic("duplicate built-in plugin: " + p.ID)
		}
		registry[p.ID] = p
	}
	return registry
}
