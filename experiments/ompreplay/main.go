// Command ompreplay compares one normalized Responses input per OMP JSONL.
// It never executes recorded commands or initializes a provider. The baseline
// excludes instructions, tool schemas, compaction summaries, custom entries,
// reasoning, media pairs and the prefix before the first complete user turn.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"reflect"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/jev"
	"foldport/internal/promptstats"
	"foldport/internal/storagecfg"
)

type report struct {
	selection
	File            int `json:"file_number"`
	Batches         int `json:"first_view_batches"`
	Outputs         int `json:"changed_outputs"`
	Scripts         int `json:"changed_scripts"`
	SearchReceipts  int `json:"shortened_search_receipts"`
	Recovered       int `json:"verified_originals"`
	RawBytes        int `json:"raw_input_bytes"`
	CandidateBytes  int `json:"candidate_input_bytes"`
	RawTokens       int `json:"raw_est_tokens"`
	BeforeSearch    int `json:"before_search_compaction_est_tokens"`
	BeforeJSON      int `json:"before_json_compaction_est_tokens"`
	CandidateTokens int `json:"candidate_est_tokens"`
	ModelCalls      int `json:"model_calls"`
}

const session = "offline"
const prefix = `{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":`

func body(items []item) ([]byte, error) {
	input, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, len(prefix)+len(input)+1)
	b = append(b, prefix...)
	b = append(b, input...)
	return append(b, '}'), nil
}

func compare(ctx context.Context, store *archive.Store, items []item, r *report) error {
	p := jev.DefaultPolicy()
	p.DeduplicateHistory, p.TrimScripts = true, true
	// Pin new results in chronological first-view order. Jev's decision for
	// each fresh batch needs only its task and complete exchanges. Apply
	// history passes on the same complete input with all pins present.
	var batch []item
	var user item
	pending := 0
	for _, x := range items {
		if x.Role == "user" {
			user = x
		}
		if x.Type == "function_call" {
			if pending == 0 {
				batch = append(batch[:0], user)
			}
			pending++
		}
		if pending == 0 {
			continue
		}
		batch = append(batch, x)
		if x.Type == "function_call_output" {
			pending--
		}
		if pending == 0 {
			b, err := body(batch)
			if err != nil {
				return err
			}
			v, err := jev.Prepare(ctx, store, session, 0, b, p, true)
			if err != nil || !v.Armed() {
				return errors.New("first-view preparation failed or not armed")
			}
			r.Batches++
		}
	}
	raw, err := body(items)
	if err != nil {
		return err
	}
	project := func(policy jev.Policy) ([]byte, int, error) {
		views, err := jev.Prepare(ctx, store, session, 0, raw, policy, true)
		if err != nil || !views.Armed() {
			return nil, 0, errors.New("full input rejected by Jev")
		}
		return views.Render(ctx, raw)
	}
	control, _, err := project(p)
	if err != nil {
		return errors.New("control render failed")
	}
	r.BeforeSearch = promptstats.Tokens(promptstats.Weight(control[len(prefix) : len(control)-1]))
	p.CompactSearchHistory = true
	search, _, err := project(p)
	if err != nil {
		return errors.New("search render failed")
	}
	r.BeforeJSON = promptstats.Tokens(promptstats.Weight(search[len(prefix) : len(search)-1]))
	p.CompactJSONHistory = true
	out, changes, err := project(p)
	if err != nil {
		return errors.New("candidate render failed")
	}
	var result struct{ Input []item }
	if json.Unmarshal(out, &result) != nil || len(result.Input) != len(items) {
		return errors.New("invalid projection")
	}
	for i, before := range items {
		after := result.Input[i]
		if reflect.DeepEqual(before, after) {
			continue
		}
		if !recoverChange(ctx, store, before, after, r) {
			return fmt.Errorf("unexpected change or recovery failed at item %d", i)
		}
		r.Recovered++
	}
	if changes != r.Recovered {
		return errors.New("render count differs from verified originals")
	}
	a, b := raw[len(prefix):len(raw)-1], out[len(prefix):len(out)-1]
	r.RawBytes, r.CandidateBytes = len(a), len(b)
	r.RawTokens, r.CandidateTokens = promptstats.Tokens(promptstats.Weight(a)), promptstats.Tokens(promptstats.Weight(b))
	return nil
}

func recoverChange(ctx context.Context, store *archive.Store, before, after item, r *report) bool {
	var marker, original, kind string
	switch {
	case before.Type == "function_call_output" && !before.IsError && before.Output != nil && after.Output != nil && archive.IsToolPointer(*after.Output):
		marker = strings.TrimPrefix(*after.Output, archive.ToolHeader)
		original, kind = *before.Output, "tool"
		after.Output = before.Output
		r.Outputs++
	case before.Type == "function_call" && before.Name == "eval":
		var a, b map[string]json.RawMessage
		if json.Unmarshal([]byte(before.Arguments), &a) != nil || json.Unmarshal([]byte(after.Arguments), &b) != nil ||
			json.Unmarshal(a["code"], &original) != nil || json.Unmarshal(b["code"], &marker) != nil {
			return false
		}
		delete(a, "code")
		delete(b, "code")
		var ok bool
		marker, ok = strings.CutPrefix(marker, "// [Foldport archived eval script: ")
		if !ok || !reflect.DeepEqual(a, b) {
			return false
		}
		kind, after.Arguments = "tool_call", before.Arguments
		r.Scripts++
	default:
		return false
	}
	ref, _, ok := strings.Cut(marker, "]\n")
	if !ok || before != after {
		return false
	}
	entry, err := store.Get(ctx, session, ref)
	if kind == "tool" && entry.Kind == "fold" {
		kind = "fold"
		r.SearchReceipts++
	}
	return err == nil && entry.Ref == ref && entry.Kind == kind && entry.Text == original
}

func replay(path, leaf string, r *report) error {
	items, err := readItems(path, leaf, &r.selection)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "ompreplay-")
	if err != nil {
		return errors.New("temporary directory unavailable")
	}
	defer os.RemoveAll(dir)
	groups, err := archive.OpenGroups(dir, []string{"default"}, map[string]storagecfg.SQLite{
		"default": {Synchronous: "NORMAL"},
	})
	if err != nil {
		return errors.New("temporary archive unavailable")
	}
	defer groups.Close()
	store, _ := groups.Store("default")
	return compare(context.Background(), store, items, r)
}

func main() {
	leaf := flag.String("leaf", "", "selected entry ID (default last indexed entry)")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: ompreplay [-leaf id] transcript.jsonl ...")
		os.Exit(2)
	}
	for i, path := range flag.Args() {
		r := report{File: i + 1}
		if err := replay(path, *leaf, &r); err != nil {
			fmt.Fprintf(os.Stderr, "file %d: %v\n", i+1, err)
			os.Exit(1)
		}
		if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
			os.Exit(1)
		}
	}
}
