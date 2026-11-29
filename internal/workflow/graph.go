package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrBudgetExceeded permits callers to apply results of completed planner stages.
var ErrBudgetExceeded = errors.New("workflow budget exceeded")

type schedule struct {
	pending  []int
	children [][]int
	roots    []int
}

func Validate(g Graph, ops Registry, maxNodes int) error {
	_, err := prepare(g, ops, maxNodes, nil)
	return err
}

func prepare(g Graph, ops Registry, maxNodes int, previous Inputs) (*schedule, error) {
	if len(g) > maxNodes {
		return nil, fmt.Errorf("%w: %d nodes requested, %d available", ErrBudgetExceeded, len(g), maxNodes)
	}
	index := make(map[string]int, len(g))
	for i, node := range g {
		if strings.TrimSpace(node.ID) == "" {
			return nil, fmt.Errorf("node %d has an empty id", i)
		}
		_, current := index[node.ID]
		_, prior := previous[node.ID]
		if current || prior {
			return nil, fmt.Errorf("duplicate node id %q", node.ID)
		}
		if ops[node.Op].Run == nil {
			return nil, fmt.Errorf("node %q: unavailable operation %q", node.ID, node.Op)
		}
		if len(node.Args) != 0 && !json.Valid(node.Args) {
			return nil, fmt.Errorf("node %q: invalid JSON arguments", node.ID)
		}
		index[node.ID] = i
	}

	s := &schedule{pending: make([]int, len(g)), children: make([][]int, len(g))}
	lastUse := make(map[string]int)
	for i, node := range g {
		for _, dep := range node.Needs {
			if lastUse[dep] == i+1 {
				return nil, fmt.Errorf("node %q: duplicate dependency %q", node.ID, dep)
			}
			lastUse[dep] = i + 1
			if _, satisfied := previous[dep]; satisfied {
				continue
			}
			parent, ok := index[dep]
			if !ok {
				return nil, fmt.Errorf("node %q: unknown dependency %q", node.ID, dep)
			}
			s.pending[i]++
			s.children[parent] = append(s.children[parent], i)
		}
		if s.pending[i] == 0 {
			s.roots = append(s.roots, i)
		}
	}
	// Check the entire graph before invoking even an independent operation.
	pending := slices.Clone(s.pending)
	queue := slices.Clone(s.roots)
	for head := 0; head < len(queue); head++ {
		for _, next := range s.children[queue[head]] {
			pending[next]--
			if pending[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if len(queue) != len(g) {
		return nil, errors.New("workflow contains a dependency cycle")
	}
	return s, nil
}

func Run(ctx context.Context, g Graph, ops Registry, maxNodes int) (Inputs, error) {
	return runStage(ctx, g, ops, maxNodes, nil)
}

type completion struct {
	index int
	value json.RawMessage
	err   error
}

// runStage publishes a whole stage or none of it. A single scheduler owns the
// output map. Workers get independent byte slices because RawMessage is mutable.
func runStage(ctx context.Context, g Graph, ops Registry, remaining int, previous Inputs) (Inputs, error) {
	s, err := prepare(g, ops, remaining, previous)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	outputs := make(Inputs, len(g))
	finished := make(chan completion, len(g))
	launch := func(i int) {
		node := g[i]
		deps := make(Inputs, len(node.Needs))
		for _, id := range node.Needs {
			value, ok := outputs[id]
			if !ok {
				value = previous[id]
			}
			deps[id] = bytes.Clone(value)
		}
		op := ops[node.Op]
		args := bytes.Clone(node.Args)
		go func() {
			result := completion{index: i}
			defer func() {
				if v := recover(); v != nil {
					result.err = fmt.Errorf("operation panicked: %v", v)
				}
				finished <- result
			}()
			if result.err = ctx.Err(); result.err != nil {
				return
			}
			result.value, result.err = op.Run(ctx, args, deps)
			if result.err == nil && !json.Valid(result.value) {
				result.err = errors.New("operation returned invalid JSON")
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, i := range s.roots {
		launch(i)
	}
	for len(outputs) < len(g) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-finished:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			node := g[result.index]
			if result.err != nil {
				return nil, fmt.Errorf("node %q (%s): %w", node.ID, node.Op, result.err)
			}
			outputs[node.ID] = result.value
			for _, next := range s.children[result.index] {
				s.pending[next]--
				if s.pending[next] == 0 {
					launch(next)
				}
			}
		}
	}
	return outputs, nil
}
