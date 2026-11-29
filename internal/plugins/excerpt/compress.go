package excerpt

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/toolresult"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{ID: "compress", API: pluginrt.APIVersion, Requires: []string{scoped.Service}, Optional: []string{toolresult.LogService}, Setup: func(h pluginrt.Host, raw json.RawMessage) error {
	logs, _ := h.Service(toolresult.LogService).(toolresult.LogPruner)
	policy := excerptPolicy{logs: logs}
	return projection.RegisterOperation(h, raw, pluginrt.Kernel{Name: "excerpt.compress", Description: "Shorten archived function_call_output strings. Optional indices (input array positions) and refs select matching outputs, default all. min_bytes (default 4096, positive) is the original size threshold. max_bytes (default 1536, minimum 256) includes the reference. strategy defaults to auto: json samples records from a collection, diff keeps paths, hunks and changes, log keeps diagnostic and unusual line patterns, and text keeps the beginning and end. Unrecognized content uses text. Retrieve the ref for the exact original.", ReadsTurn: true, Run: policy.compress})
}}

type excerptPolicy struct {
	logs toolresult.LogPruner
}

func (p excerptPolicy) compress(ctx context.Context, c *pluginrt.Call, raw json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	a := struct {
		Indices  []int    `json:"indices"`
		Refs     []string `json:"refs"`
		MinBytes int      `json:"min_bytes"`
		MaxBytes int      `json:"max_bytes"`
		Strategy string   `json:"strategy"`
	}{MinBytes: 4096, MaxBytes: 1536, Strategy: "auto"}
	if err := projection.DecodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.MinBytes < 1 || a.MaxBytes < 256 {
		return nil, errors.New("compress requires min_bytes >= 1 and max_bytes >= 256")
	}
	switch a.Strategy {
	case "auto", "json", "diff", "log", "text":
	default:
		return nil, errors.New("compress strategy must be auto, json, diff, log, or text")
	}
	for _, index := range a.Indices {
		if index < 0 {
			return nil, errors.New("negative input index")
		}
	}
	t, err := projection.From(c)
	if err != nil {
		return nil, err
	}
	r := projection.Result{Operation: "compress"}
	outputs := t.Tools
	if p.logs != nil {
		outputs = t.NamedTools
	}
	for s := range outputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(s.Text) < a.MinBytes || len(s.Text) <= a.MaxBytes {
			continue
		}
		if (a.Indices != nil || a.Refs != nil) && !slices.Contains(a.Indices, s.Index) && !slices.Contains(a.Refs, s.Ref) {
			continue
		}
		var text string
		if p.logs != nil && toolresult.IsShell(s.Name) {
			kept, handled := p.logs(s.Name, s.Arguments, s.Text)
			if !handled || kept == "" {
				continue
			}
			text = archive.LogView(s.Ref, "", kept)
			if len(text) > a.MaxBytes {
				continue
			}
		} else {
			if p.logs != nil && toolresult.Classify(s.Name, s.Arguments, s.Text) != toolresult.Data {
				continue
			}
			text = shorten(s.Text, s.Ref, a.MaxBytes, a.Strategy)
		}
		if len(text) < len(s.Text) {
			r.Replacements = append(r.Replacements, projection.Replacement{Index: s.Index, Ref: s.Ref, Text: text})
		}
	}
	return t.Issue(&r)
}

func shorten(text, ref string, limit int, strategy string) string {
	header := projection.ToolHeader + ref + "]\n"
	budget := limit - len(header)
	if len(text) <= limit || budget < len(projection.Gap)+16 {
		return text
	}
	if out := sampleToolOutput(text, strategy, budget); out != "" {
		return header + out
	}
	available := budget - len(projection.Gap)
	head := prefix(text, available/2)
	return header + head + projection.Gap + suffix(text, available-len(head))
}

func prefix(s string, n int) string { return projection.Prefix(s, n) }

func suffix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}
