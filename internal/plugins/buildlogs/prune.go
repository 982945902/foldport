// Package buildlogs contributes a deterministic first-view policy and a standalone DAG kernel.
package buildlogs

import (
	"context"
	"encoding/json"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/toolresult"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{
	ID: "build_logs", API: pluginrt.APIVersion,
	Requires: []string{scoped.Service, "archive.retrieve"}, Provides: []string{toolresult.LogService},
	Setup: func(h pluginrt.Host, cfg json.RawMessage) error {
		if err := pluginrt.Decode(cfg, &struct{}{}); err != nil {
			return err
		}
		if err := h.Provide(toolresult.LogService, toolresult.LogPruner(toolresult.PruneLog)); err != nil {
			return err
		}
		return h.Kernel(pluginrt.Kernel{Name: "logs.prune", Description: "Remove recognized build and test progress lines from archived output and keep diagnostics with the original reference.", ReadsTurn: true, Run: prune})
	},
}

func prune(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	if err := pluginrt.Decode(args, &struct{}{}); err != nil {
		return nil, err
	}
	t, err := projection.From(c)
	if err != nil {
		return nil, err
	}
	result := projection.Result{Operation: "logs.prune"}
	for s := range t.NamedTools {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		kept, handled := toolresult.PruneLog(s.Name, s.Arguments, s.Text)
		if !handled || kept == "" {
			continue
		}
		view := archive.LogView(s.Ref, "", kept)
		if len(view) < len(s.Text) {
			result.Replacements = append(result.Replacements, projection.Replacement{Index: s.Index, Ref: s.Ref, Text: view})
		}
	}
	return t.Issue(&result)
}
