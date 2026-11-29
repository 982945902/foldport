// Package history mounts history projection and model-authored compression.
package history

import (
	"context"
	"encoding/json"
	"log"
	"net/http"

	"foldport/internal/frame"
	folds "foldport/internal/history"
	"foldport/internal/pluginrt"
	"foldport/internal/scoped"
	"foldport/internal/toolresult"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{
	ID: "history", API: pluginrt.APIVersion, Requires: []string{scoped.Service},
	Optional: []string{"archive.expand", "archive.retrieve", toolresult.QuietService}, Setup: setup,
}

func setup(h pluginrt.Host, raw json.RawMessage) error {
	p := folds.DefaultPolicy()
	if err := pluginrt.Decode(raw, &p); err != nil {
		return err
	}
	p.QuietReceipts = h.Service(toolresult.QuietService) != nil
	if err := p.Validate(); err != nil {
		return err
	}
	a, err := scoped.Resolve(h)
	if err != nil {
		return err
	}
	err = h.Kernel(pluginrt.Kernel{
		Name: "history.project", Description: "Project recoverable history folds into the current Responses turn.", WritesTurn: true,
		Run: func(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			f, err := frame.From(c)
			if err != nil {
				return nil, err
			}
			store, err := a.Store(c)
			if err != nil {
				return nil, err
			}
			body, err := folds.Project(ctx, store, c.Session, a.TTL, f.Body, p)
			if err != nil {
				log.Printf("history projection in group %s: %v", c.Group, err)
				return nil, pluginrt.Errorf(http.StatusServiceUnavailable, "archive commit failed")
			}
			f.Body = body
			return json.RawMessage(`{}`), nil
		},
	})
	if err != nil || p.Author != "model" || (h.Service("archive.expand") == nil && h.Service("archive.retrieve") == nil) {
		return err
	}
	if err := h.Kernel(pluginrt.Kernel{
		Name: "history.compress", Description: "Commit summaries of offered history ranges in this conversation.",
		Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			var input struct {
				Content string `json:"content"`
			}
			if err := pluginrt.Decode(args, &input); err != nil {
				return nil, err
			}
			store, err := a.Store(c)
			if err != nil {
				return nil, err
			}
			refs, err := folds.Compress(ctx, store, c.Session, a.TTL, p, input.Content)
			if err != nil {
				return nil, err
			}
			return json.Marshal(struct {
				Refs []string `json:"refs"`
			}{refs})
		},
	}); err != nil {
		return err
	}
	return h.Tool(pluginrt.Tool{
		Approval: "write",
		Name:     "compress", Description: "Commit the current model's summaries of offered history ranges in one batch.",
		Target: "history.compress", InputSchema: json.RawMessage(`{"type":"object","properties":{"content":{"type":"string","minLength":1}},"required":["content"],"additionalProperties":false}`),
	})
}
