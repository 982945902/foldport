// Package planner contributes a bounded planning kernel. Its dependencies supply resource facts.
package planner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"foldport/internal/frame"
	"foldport/internal/pluginrt"
	"foldport/internal/provider"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{ID: "planner", API: pluginrt.APIVersion, Setup: setup}

type config struct {
	Allow    []string                `json:"allow"`
	Fallback workflow.Graph          `json:"fallback"`
	Model    *workflow.PlannerConfig `json:"model,omitempty"`
	MaxNodes int                     `json:"max_nodes"`
}

func setup(h pluginrt.Host, raw json.RawMessage) error {
	cfg := config{MaxNodes: 32}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	if cfg.MaxNodes < 1 {
		return errors.New("planner max_nodes must be positive")
	}
	var model provider.Model
	if cfg.Model != nil {
		if err := cfg.Model.Validate(); err != nil {
			return err
		}
		var err error
		model, err = cfg.Model.ResolveChat(h.Providers(), true)
		if err != nil {
			return err
		}
	}
	var allowed workflow.Registry
	var fallback *workflow.Stage
	h.OnReady(func(profile *pluginrt.Profile) error {
		var err error
		allowed, err = profile.Select(cfg.Allow)
		if err != nil {
			return err
		}
		fallback, err = workflow.Compile(context.Background(), cfg.Fallback, allowed, cfg.MaxNodes, nil)
		return err
	})
	return h.Kernel(pluginrt.Kernel{Name: "planner.plan", Description: "Choose and execute a bounded stage of context operations", WritesTurn: true, Run: func(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, in workflow.Inputs) (json.RawMessage, error) {
		f, err := frame.From(c)
		if err != nil {
			return nil, err
		}
		if len(in) != 1 {
			return nil, fmt.Errorf("planner.plan requires exactly one facts dependency, got %d", len(in))
		}
		var facts json.RawMessage
		for _, v := range in {
			facts = v
		}
		var results workflow.Inputs
		source := "graph"
		if cfg.Model != nil {
			start := time.Now()
			results, err = workflow.PlanAndRun(ctx, *cfg.Model, model, facts, allowed)
			switch {
			case ctx.Err() != nil:
				model.Log(ctx, "planner", "cancelled", time.Since(start))
				return nil, ctx.Err()
			case err == nil:
				source = "model"
			case errors.Is(err, workflow.ErrBudgetExceeded) && len(results) > 0:
				source = "model-partial"
			default:
				log.Printf("context planner: %v", err)
				source = "fallback"
			}
			model.Log(ctx, "planner", source, time.Since(start))
		}
		if source == "graph" || source == "fallback" {
			results, err = fallback.Run(ctx, allowed, nil)
			if err != nil {
				return nil, err
			}
		}
		f.Header.Set("X-Foldport-Plan", source)
		f.Header.Set("X-Foldport-Nodes", strconv.Itoa(len(results)))
		return json.Marshal(results)
	}})
}
