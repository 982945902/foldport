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
}

type Graph []Node
type Inputs map[string]json.RawMessage

type Operation struct {
	Description string
	Run         func(context.Context, json.RawMessage, Inputs) (json.RawMessage, error)
}

type Registry map[string]Operation
