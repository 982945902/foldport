package pluginrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"foldport/internal/workflow"
)

const maxGraphNodes = 4096

func (p *Profile) compile() error {
	p.operations = make(workflow.Registry, len(p.kernels)+len(p.graphs))
	for name, k := range p.kernels {
		p.operations[name] = workflow.Operation{
			Description: k.Description, WritesTurn: k.WritesTurn, ReadsTurn: k.ReadsTurn, Cost: 1,
			Run: func(ctx context.Context, args json.RawMessage, in workflow.Inputs) (json.RawMessage, error) {
				return k.Run(ctx, FromContext(ctx), args, in)
			},
		}
	}
	for name := range p.graphs {
		if _, exists := p.kernels[name]; exists {
			return fmt.Errorf("graph and kernel both named %q", name)
		}
	}
	visiting := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if _, done := p.operations[name]; done {
			return nil
		}
		g, found := p.graphs[name]
		if !found {
			return fmt.Errorf("unavailable kernel or graph %q", name)
		}
		if visiting[name] {
			return fmt.Errorf("recursive subgraph %q", name)
		}
		visiting[name] = true
		var reads, writes, hasOutput bool
		for _, n := range g.Nodes {
			if err := visit(n.Op); err != nil {
				return fmt.Errorf("graph %s, node %s: %w", name, n.ID, err)
			}
			op := p.operations[n.Op]
			reads = reads || op.ReadsTurn
			writes = writes || op.WritesTurn
			hasOutput = hasOutput || n.ID == g.Output
		}
		if !hasOutput {
			return fmt.Errorf("graph %q must select an existing output node, got %q", name, g.Output)
		}
		stage, err := workflow.Compile(context.Background(), g.Nodes, p.operations, maxGraphNodes, nil)
		if err != nil {
			return fmt.Errorf("graph %s: %w", name, err)
		}
		p.operations[name] = workflow.Operation{Description: "Run the configured " + name + " graph", ReadsTurn: reads, WritesTurn: writes, Cost: stage.Cost(), Run: func(ctx context.Context, args json.RawMessage, in workflow.Inputs) (json.RawMessage, error) {
			values, err := stage.RunWithRoots(ctx, p.operations, nil, args, in)
			if err != nil {
				return nil, err
			}
			return values[g.Output], nil
		}}
		delete(visiting, name)
		return nil
	}
	for name := range p.graphs {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

func (p *Profile) Invoke(ctx context.Context, c *Call, name string, args json.RawMessage, in workflow.Inputs) (json.RawMessage, error) {
	if c == nil {
		return nil, errors.New("missing invocation scope")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	op, ok := p.operations[name]
	if !ok {
		return nil, fmt.Errorf("unknown kernel or graph %q", name)
	}
	if FromContext(ctx) != c {
		ctx = WithCall(ctx, c)
	}
	value, err := op.Run(ctx, args, in)
	if err == nil && !json.Valid(value) {
		return nil, fmt.Errorf("%s returned invalid JSON", name)
	}
	return value, err
}

// Select builds the planner's immutable, profile-local allow-list at configuration time.
func (p *Profile) Select(names []string) (workflow.Registry, error) {
	out := make(workflow.Registry, len(names))
	for _, name := range names {
		op, ok := p.operations[name]
		if !ok {
			return nil, fmt.Errorf("planner references unavailable operation %q", name)
		}
		if op.WritesTurn {
			return nil, fmt.Errorf("planner operation %q directly mutates the request; place it in the enclosing graph", name)
		}
		if _, duplicate := out[name]; duplicate {
			return nil, fmt.Errorf("duplicate planner operation %q", name)
		}
		out[name] = op
	}
	return out, nil
}
