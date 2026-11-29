package projection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"

	"foldport/internal/frame"
	"foldport/internal/pluginrt"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{ID: "projection", API: pluginrt.APIVersion, Setup: func(h pluginrt.Host, raw json.RawMessage) error {
	if err := pluginrt.Decode(raw, &struct{}{}); err != nil {
		return err
	}
	if err := h.Kernel(pluginrt.Kernel{Name: "context.facts", Description: "Describe the question, tool outputs, visible history blocks, and remaining context budget.", ReadsTurn: true, Run: Facts}); err != nil {
		return err
	}
	return h.Kernel(pluginrt.Kernel{Name: "context.apply", Description: "Apply issued projection results to the current Responses request.", WritesTurn: true, Run: Apply})
}}

func Facts(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t, err := From(c)
	if err != nil {
		return nil, err
	}
	f, _ := frame.From(c)
	return t.Facts(f.ContextTokens), nil
}

func Apply(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t, err := From(c)
	if err != nil {
		return nil, err
	}
	f, _ := frame.From(c)
	body, err := t.Apply(inputs, f.ContextTokens)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.Body = body
	if f.Header.Get("X-Foldport-Plan") == "" {
		f.Header.Set("X-Foldport-Plan", "graph")
		f.Header.Set("X-Foldport-Nodes", strconv.Itoa(len(inputs)))
	}
	return json.RawMessage("{}"), nil
}

// RegisterOperation attaches profile defaults to one feature's turn kernel.
func RegisterOperation(h pluginrt.Host, raw json.RawMessage, k pluginrt.Kernel) error {
	var cfg struct {
		Defaults map[string]json.RawMessage `json:"defaults"`
	}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	if len(cfg.Defaults) > 0 {
		defaults, err := json.Marshal(cfg.Defaults)
		if err != nil {
			return err
		}
		k.Description += " Configured defaults: " + string(defaults)
		run := k.Run
		k.Run = func(ctx context.Context, c *pluginrt.Call, raw json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
			if len(raw) == 0 {
				return run(ctx, c, defaults, inputs)
			}
			args := maps.Clone(cfg.Defaults)
			if err := json.Unmarshal(raw, &args); err != nil || args == nil {
				return nil, errors.New("operation args must be a JSON object")
			}
			merged, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			return run(ctx, c, merged, inputs)
		}
	}
	return h.Kernel(k)
}

func DecodeArgs(raw json.RawMessage, args any) error {
	if len(raw) == 0 {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("operation args must be a JSON object")
	}
	return pluginrt.Decode(raw, args)
}
