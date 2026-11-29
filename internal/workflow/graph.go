package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/cloudwego/eino/compose"
)

// ErrBudgetExceeded permits callers to apply results of completed planner stages.
var ErrBudgetExceeded = errors.New("workflow budget exceeded")

// A Stage can serve concurrent requests. The graph holds operation names and
// arguments; each invocation supplies its own turn-bound operation registry.
type Stage struct {
	runner compose.Runnable[Inputs, Inputs]
	cost   int
}

func (s *Stage) Cost() int { return s.cost }

// Compile validates a whole stage before any operation runs. Previous-stage
// IDs are available as graph inputs and cannot be redefined by a later stage.
func Compile(ctx context.Context, nodes Graph, ops Registry, limit int, previous Inputs) (*Stage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cost, err := stageCost(nodes, ops, limit)
	if err != nil {
		return nil, err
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
	return &Stage{runner: runner, cost: cost}, nil
}

func (n Node) invoke(ctx context.Context, input Inputs, registries ...Registry) (Inputs, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scope := ctx.Value(stageKey{}).(*stageScope)
	scope.mu.Lock()
	if scope.closed {
		scope.mu.Unlock()
		return nil, context.Canceled
	}
	scope.active.Add(1)
	scope.mu.Unlock()
	defer scope.active.Done()
	if n.When != nil {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(input[n.When.Node], &fields); err != nil {
			return nil, fmt.Errorf("node %s condition: %w", n.ID, err)
		}
		v := fields[n.When.Field]
		if string(v) == "false" || fields == nil {
			return Inputs{n.ID: json.RawMessage(`null`)}, nil
		}
		if string(v) != "true" {
			return nil, fmt.Errorf("node %s: condition %s.%s is not boolean", n.ID, n.When.Node, n.When.Field)
		}
	}
	op := registries[0][n.Op]
	if op.Run == nil {
		return nil, fmt.Errorf("node %q: unavailable operation %q", n.ID, n.Op)
	}
	deps := make(Inputs, len(n.Needs))
	for _, id := range n.Needs {
		deps[id] = bytes.Clone(input[id])
	}
	args := n.Args
	if len(n.Needs) == 0 {
		for key, value := range scope.inputs {
			deps[key] = bytes.Clone(value)
		}
		var err error
		args, err = overlay(args, scope.args)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", n.ID, err)
		}
	}
	value, err := op.Run(ctx, bytes.Clone(args), deps)
	if err != nil {
		return nil, fmt.Errorf("node %q (%s): %w", n.ID, n.Op, err)
	}
	if !json.Valid(value) {
		return nil, fmt.Errorf("node %q (%s) returned invalid JSON", n.ID, n.Op)
	}
	return Inputs{n.ID: value}, nil
}

type stageKey struct{}
type stageScope struct {
	args   json.RawMessage
	inputs Inputs
	mu     sync.Mutex
	closed bool
	active sync.WaitGroup
}

// Invocation arguments override root defaults. Inner nodes use their declared args.
func overlay(defaults, args json.RawMessage) (json.RawMessage, error) {
	if len(args) == 0 {
		return defaults, nil
	}
	if len(defaults) == 0 {
		return args, nil
	}
	var base, overrides map[string]json.RawMessage
	if json.Unmarshal(defaults, &base) != nil || base == nil || json.Unmarshal(args, &overrides) != nil || overrides == nil {
		return nil, errors.New("graph arguments must be JSON objects")
	}
	maps.Copy(base, overrides)
	return json.Marshal(base)
}

func (s *Stage) Run(ctx context.Context, ops Registry, previous Inputs) (Inputs, error) {
	return s.RunWithRoots(ctx, ops, previous, nil, nil)
}

func (s *Stage) RunWithRoots(ctx context.Context, ops Registry, previous Inputs, args json.RawMessage, inputs Inputs) (Inputs, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.runner == nil {
		return Inputs{}, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	scope := &stageScope{args: args, inputs: inputs}
	defer func() {
		cancel()
		scope.mu.Lock()
		scope.closed = true
		scope.mu.Unlock()
		scope.active.Wait()
	}()
	values, err := s.runner.Invoke(context.WithValue(ctx, stageKey{}, scope), previous, compose.WithLambdaOption(ops))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return values, err
}
