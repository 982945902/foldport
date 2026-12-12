package jev

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/promptstats"
	"foldport/internal/toolresult"
)

// Repeated full results are a projection, independent of durable first-view
// decisions. Bind both ends before history folding, then require the newer
// result to remain present in full on this exact branch at render time.
type duplicate struct {
	proof string
	group *duplicateGroup
}

type duplicateGroup struct {
	newer, proof string
	original     archive.Original
}

// Protect at least 5k estimated tokens of full tool output, plus the entire
// current turn. Apply both before and after folding to protect both tails.
func (v Views) historyEnd(r request) int {
	weight := 0
	for i := len(r.results) - 1; i >= 0; i-- {
		x := r.results[i]
		if x.resultIndex < r.lastUser && weight >= 5000*4 {
			return i + 1
		}
		if weight < 5000*4 && v.byID[x.id].value == nil {
			weight += promptstats.Weight(x.output.data)
		}
	}
	return 0
}

func (v Views) duplicates(r request, policy Policy) map[string]duplicate {
	if !policy.DeduplicateHistory || r.lastUser < 2 || strings.TrimSpace(r.task) == "" {
		return nil
	}
	end := v.historyEnd(r)
	if end == 0 {
		return nil
	}
	type key struct {
		tool, namespace, args string
		output                [sha256.Size]byte
	}
	type witness struct {
		call  *exchange
		group *duplicateGroup
	}
	seen := make(map[key]*witness)
	var matches map[string]duplicate
	for i := len(r.results) - 1; i >= 0; i-- {
		x := r.results[i]
		if !x.eligible || x.ambiguous || x.typ != "function_call" || len(x.output.data) <= toolresult.TrimByteThreshold ||
			v.byID[x.id].value != nil || v.scripts[x.id].value != nil || v.protected[x.id] || v.history[x.id].value != nil || policy.excludes(x.tool) {
			continue
		}
		name := x.qualifiedTool()
		if !toolresult.HistoryTool(name) || policy.excludes(name) || toolresult.IsRecovery(name) {
			continue
		}
		k := key{x.tool, x.callMeta[1], x.args, sha256.Sum256(x.output.data)}
		newer := seen[k]
		if newer == nil {
			seen[k] = &witness{call: x}
			continue
		}
		if i >= end || x.resultIndex >= newer.call.callIndex || !bytes.Equal(x.output.data, newer.call.output.data) {
			continue
		}
		if newer.group == nil {
			o, ok := x.original()
			if !ok {
				continue
			}
			text, ok := plainText(o)
			if !ok || len(text) <= toolresult.TrimByteThreshold || !toolresult.HistoryCandidate(name, x.args, text) {
				continue
			}
			newer.group = &duplicateGroup{newer.call.id, newer.call.proof(o), o}
		}
		if matches == nil {
			matches = make(map[string]duplicate)
		}
		matches[x.id] = duplicate{x.proof(newer.group.original), newer.group}
	}
	return matches
}

// A missing or changed witness leaves the older result in full.
func (v Views) renderDuplicates(ctx context.Context, r request) (map[string]replacement, error) {
	if len(v.repeated) == 0 || !r.ready || strings.TrimSpace(r.task) == "" {
		return nil, nil
	}
	index := make(map[*duplicateGroup]int)
	var entries []archive.Original
	var ids []string
	for _, x := range r.results[:v.historyEnd(r)] {
		d, match := v.repeated[x.id]
		if !match {
			continue
		}
		newer := r.byID[d.group.newer]
		if newer == nil || x.resultIndex >= newer.callIndex {
			continue
		}
		if _, seen := index[d.group]; !seen {
			o, ok := newer.original()
			if !ok || newer.proof(o) != d.group.proof {
				index[d.group] = -1
				continue
			}
			index[d.group] = len(entries)
			entries = append(entries, d.group.original)
		} else if index[d.group] < 0 {
			continue
		}
		ids = append(ids, x.id)
	}
	if len(entries) == 0 {
		return nil, nil
	}
	refs, err := v.store.PutBatch(ctx, v.session, entries, v.ttl)
	if err != nil {
		return nil, err
	}
	values := make([][]byte, len(refs))
	for i, ref := range refs {
		if sameEntry(ctx, v.store, v.session, ref, entries[i]) {
			values[i], _ = json.Marshal(pointer(ref, v.tool, "[Identical output repeated in full later]"))
		}
	}
	out := make(map[string]replacement, len(ids))
	for _, id := range ids {
		d := v.repeated[id]
		i := index[d.group]
		if values[i] != nil {
			out[id] = replacement{proof: d.proof, ref: refs[i], value: values[i]}
		}
	}
	return out, nil
}
