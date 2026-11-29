package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/compose"
)

// ErrBudgetExceeded permits callers to apply results of completed planner stages.
var ErrBudgetExceeded = errors.New("workflow budget exceeded")

// A Stage can serve concurrent requests. The graph holds operation names and
// arguments; each invocation supplies its own turn-bound operation registry.
type Stage struct {
	runner compose.Runnable[Inputs, Inputs]
}

// Compile validates a whole stage before any operation runs. Previous-stage
// IDs are available as graph inputs and cannot be redefined by a later stage.
func Compile(ctx context.Context, nodes Graph, ops Registry, limit int, previous Inputs) (*Stage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(nodes) > limit {
		return nil, fmt.Errorf("%w: %d nodes requested, %d available", ErrBudgetExceeded, len(nodes), limit)
	}
	if len(nodes) == 0 {
		return &Stage{}, nil
	}
	graph := compose.NewGraph[Inputs, Inputs]()
	keys := make(map[string]string, len(nodes))
	for i, node := range nodes {
		if strings.TrimSpace(node.ID) == "" {
			return nil, fmt.Errorf("node %d has an empty id", i)
		}
		_, prior := previous[node.ID]
		if _, exists := keys[node.ID]; exists || prior {
			return nil, fmt.Errorf("duplicate node id %q", node.ID)
		}
		if ops[node.Op].Run == nil {
			return nil, fmt.Errorf("node %q: unavailable operation %q", node.ID, node.Op)
		}
		if len(node.Args) != 0 && !json.Valid(node.Args) {
			return nil, fmt.Errorf("node %q: invalid JSON arguments", node.ID)
		}
		// User IDs can include Eino's reserved START and END keys.
		key := "node:" + node.ID
		keys[node.ID] = key
		lambda := compose.InvokableLambdaWithOption(node.invoke, compose.WithLambdaType(node.Op))
		if err := graph.AddLambdaNode(key, lambda, compose.WithNodeName(node.ID)); err != nil {
			return nil, err
		}
	}
	seenAt := make(map[string]int)
	for i, node := range nodes {
		key := keys[node.ID]
		fromStart := len(node.Needs) == 0
		for _, dep := range node.Needs {
			if seenAt[dep] == i+1 {
				return nil, fmt.Errorf("node %q: duplicate dependency %q", node.ID, dep)
			}
			seenAt[dep] = i + 1
			if _, ok := previous[dep]; ok {
				fromStart = true
				continue
			}
			parent, ok := keys[dep]
			if !ok {
				return nil, fmt.Errorf("node %q: unknown dependency %q", node.ID, dep)
			}
			if err := graph.AddEdge(parent, key); err != nil {
				return nil, err
			}
		}
		if fromStart {
			if err := graph.AddEdge(compose.START, key); err != nil {
				return nil, err
			}
		}
		// Foldport publishes every node's result at the end of a successful stage.
		if err := graph.AddEdge(key, compose.END); err != nil {
			return nil, err
		}
	}
	runner, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AllPredecessor))
	if err != nil {
		return nil, err
	}
	return &Stage{runner: runner}, nil
}

func (n Node) invoke(ctx context.Context, input Inputs, registries ...Registry) (Inputs, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	op := registries[0][n.Op]
	if op.Run == nil {
		return nil, fmt.Errorf("node %q: unavailable operation %q", n.ID, n.Op)
	}
	deps := make(Inputs, len(n.Needs))
	for _, id := range n.Needs {
		deps[id] = bytes.Clone(input[id])
	}
	value, err := op.Run(ctx, bytes.Clone(n.Args), deps)
	if err != nil {
		return nil, fmt.Errorf("node %q (%s): %w", n.ID, n.Op, err)
	}
	if !json.Valid(value) {
		return nil, fmt.Errorf("node %q (%s) returned invalid JSON", n.ID, n.Op)
	}
	return Inputs{n.ID: value}, nil
}

func (s *Stage) Run(ctx context.Context, ops Registry, previous Inputs) (Inputs, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.runner == nil {
		return Inputs{}, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		values Inputs
		err    error
	}
	// Invoke can wait for a running plugin after its context expires. Keep the
	// request deadline independent and cancel outstanding siblings on error.
	done := make(chan result, 1)
	go func() {
		values, err := s.runner.Invoke(ctx, previous, compose.WithLambdaOption(ops))
		done <- result{values, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return r.values, r.err
	}
}
