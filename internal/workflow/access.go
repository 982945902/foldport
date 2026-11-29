package workflow

import (
	"fmt"
	"slices"
)

// A named graph carries the access mode and leaf cost of its constituents.
// Reject an unordered reader/writer pair before any operation executes.
func stageCost(nodes Graph, ops Registry, limit int) (int, error) {
	cost := 0
	var writers []int
	for i, n := range nodes {
		op := ops[n.Op]
		weight := max(1, op.Cost)
		if weight > limit-cost {
			return 0, fmt.Errorf("%w: stage exceeds %d leaf nodes", ErrBudgetExceeded, limit)
		}
		cost += weight
		if op.WritesTurn {
			writers = append(writers, i)
		}
		if n.When != nil && (n.When.Field == "" || !slices.Contains(n.Needs, n.When.Node)) {
			return 0, fmt.Errorf("node %q condition must name a boolean field of a declared dependency", n.ID)
		}
	}
	if len(writers) == 0 || len(nodes) < 2 {
		return cost, nil
	}
	index := make(map[string]int, len(nodes))
	for i, n := range nodes {
		index[n.ID] = i
	}
	parents, children := make([][]int, len(nodes)), make([][]int, len(nodes))
	for i, n := range nodes {
		for _, dep := range n.Needs {
			if j, ok := index[dep]; ok {
				parents[i] = append(parents[i], j)
				children[j] = append(children[j], i)
			}
		}
	}
	for _, i := range writers {
		before, after := reachable(i, parents), reachable(i, children)
		for j, n := range nodes {
			op := ops[n.Op]
			if (op.ReadsTurn || op.WritesTurn) && !before[j] && !after[j] {
				return 0, fmt.Errorf("nodes %q and %q access the same turn; declare a dependency", nodes[i].ID, n.ID)
			}
		}
	}
	return cost, nil
}

func reachable(start int, edges [][]int) []bool {
	seen := make([]bool, len(edges))
	stack := []int{start}
	seen[start] = true
	for len(stack) != 0 {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, j := range edges[i] {
			if !seen[j] {
				seen[j] = true
				stack = append(stack, j)
			}
		}
	}
	return seen
}
