package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"

	"foldport/internal/contextops"
	"foldport/internal/gateway"
	"foldport/internal/workflow"
)

type dag struct {
	graph    workflow.Graph
	planner  *workflow.PlannerConfig
	maxNodes int
	ops      bindings
}

func mountDAG(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
	cfg := struct {
		Graph    workflow.Graph          `json:"graph"`
		Planner  *workflow.PlannerConfig `json:"planner,omitempty"`
		MaxNodes int                     `json:"max_nodes"`
	}{MaxNodes: 32}
	if err := gateway.Decode(raw, &cfg); err != nil {
		return nil, err
	}
	if cfg.MaxNodes < 1 {
		return nil, errors.New("dag max_nodes must be positive")
	}
	if cfg.Planner != nil {
		if err := cfg.Planner.Validate(); err != nil {
			return nil, err
		}
	}
	d := &dag{graph: cfg.Graph, planner: cfg.Planner, maxNodes: cfg.MaxNodes, ops: catalog(m)}
	m.OnReady(func() error {
		return workflow.Validate(d.graph, d.ops.bind(nil), d.maxNodes)
	})
	return nil, m.Provide("dag", d)
}

func (d *dag) run(ctx context.Context, turn *contextops.Turn, tokens int) (workflow.Inputs, string, error) {
	ops := d.ops.bind(turn)
	source := "graph"
	if d.planner != nil {
		results, err := workflow.PlanAndRun(ctx, *d.planner, turn.Facts(tokens), ops)
		if err == nil || ctx.Err() != nil {
			return results, "model", err
		}
		log.Printf("context planner: %v", err)
		if errors.Is(err, workflow.ErrBudgetExceeded) && len(results) > 0 {
			return results, "model-partial", nil
		}
		source = "fallback"
	}
	results, err := workflow.Run(ctx, d.graph, ops, d.maxNodes)
	return results, source, err
}

// Defaults belong to one mounted operation. Each invocation gets its own map
// when a graph node or planner supplies overrides.
func withDefaults(op workflow.Operation, defaults map[string]json.RawMessage) workflow.Operation {
	if len(defaults) == 0 {
		return op
	}
	encoded, _ := json.Marshal(defaults)
	return workflow.Operation{
		Description: op.Description + " Configured defaults: " + string(encoded),
		Run: func(ctx context.Context, raw json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
			if len(raw) == 0 {
				return op.Run(ctx, encoded, inputs)
			}
			args := maps.Clone(defaults)
			if err := json.Unmarshal(raw, &args); err != nil || args == nil {
				return nil, fmt.Errorf("operation arguments must be an object: %s", raw)
			}
			merged, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			return op.Run(ctx, merged, inputs)
		},
	}
}
