package workflow

import (
	"context"
	"encoding/json"
)

// An operation only sees the results of the nodes listed in Needs.
type Node struct {
	ID    string          `json:"id"`
	Op    string          `json:"op"`
	Needs []string        `json:"needs,omitempty"`
	Args  json.RawMessage `json:"args,omitempty"`
	When  *Condition      `json:"when,omitempty"`
}

// Condition selects a boolean field returned by one declared dependency.
type Condition struct {
	Node  string `json:"node"`
	Field string `json:"field"`
}

type Graph []Node
type Inputs map[string]json.RawMessage

type Operation struct {
	Description           string
	ReadsTurn, WritesTurn bool
	// Cost counts leaf kernels when a planner selects a named graph.
	Cost int
	Run  func(context.Context, json.RawMessage, Inputs) (json.RawMessage, error)
}

type Registry map[string]Operation
