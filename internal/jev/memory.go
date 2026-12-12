package jev

import (
	"context"
	"encoding/json"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
	"foldport/internal/toolresult"
)

func (v *Views) protect(id string) {
	if v.protected == nil {
		v.protected = make(map[string]bool)
	}
	v.protected[id] = true
	delete(v.byID, id)
	delete(v.scripts, id)
}

// Apply notes only after committing the ordinary first view. A later branch or
// withdrawal must see precisely that view again. FULL results need a live,
// byte-identical archive entry before an explicit consumed marker can hide them.
func (v *Views) prepareMemory(ctx context.Context, r request, p Policy) error {
	m := p.Memory
	if m == nil || len(m.Evidence) == 0 || !r.ready || strings.TrimSpace(r.task) == "" {
		return nil
	}
	for id, script := range v.scripts {
		if m.For(script.ref).Protected() {
			v.protect(id)
		}
	}
	for id, result := range v.byID {
		if m.For(result.ref).Protected() {
			v.protect(id)
		}
	}
	if m.Kinds&(ompwire.Open|ompwire.Constraint|ompwire.Consumed) == 0 {
		return nil
	}
	var reference func(archive.Original) (string, error)
	for _, x := range r.results[:v.historyEnd(r)] {
		if v.protected[x.id] || x.typ != "function_call" || len(x.output.data) <= toolresult.TrimByteThreshold {
			continue
		}
		name := x.qualifiedTool()
		native := strings.TrimPrefix(name, "functions.")
		if p.excludes(native) || p.excludes(name) || toolresult.IsRecovery(name) {
			continue
		}
		prior := v.byID[x.id]
		if prior.ref != "" && m.For(prior.ref)&ompwire.Consumed == 0 {
			continue
		}
		listing := p.CompactJSONHistory && jsonHistoryTool(native, x.args)
		if !toolresult.HistoryTool(name) && !listing {
			continue
		}
		original, ok := x.original()
		if !ok {
			continue
		}
		ref := prior.ref
		if ref == "" {
			if reference == nil {
				reference = archive.OriginalRefs(ctx, v.session)
			}
			var err error
			ref, err = reference(original)
			if err != nil {
				return err
			}
		}
		kinds := m.For(ref)
		if kinds.Protected() {
			v.protect(x.id)
			continue
		}
		if kinds&ompwire.Consumed == 0 {
			continue
		}
		text, plain := plainText(original)
		if !plain || !(toolresult.HistoryCandidate(name, x.args, text) || listing && jsonHistoryPreview(text) != "") {
			continue
		}
		value, _ := json.Marshal(pointer(ref, v.tool, "[Already analyzed]"))
		before := prior.value
		if before == nil {
			before = x.output.data
		}
		if len(before)-len(value) < 256 || promptstats.Weight(value) >= promptstats.Weight(before) ||
			prior.ref == "" && !sameEntry(ctx, v.store, v.session, ref, original) {
			continue
		}
		if v.history == nil {
			v.history = make(map[string]replacement)
		}
		v.history[x.id] = replacement{proof: x.proof(original), ref: ref, value: value}
	}
	return nil
}
