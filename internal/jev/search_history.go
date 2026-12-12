package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
)

const searchPreview = "[Earlier search. Only the first snippet per query is shown. All references retained.] "

// Historical search receipts have their own structure. Preserve result order,
// every reference, source, title, offset and truncation flag. Unknown response
// shapes and partial failures stay literal. No original read is eligible here.
func (v *Views) searchReceipt(x *exchange, name, text string, memory *ompwire.Memory) string {
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(text)) != nil {
		return ""
	}
	raw := compact.Bytes()
	var out strings.Builder
	last := 0
	keepHits := func(hits span) bool {
		if bytes.Equal(hits.data, []byte("null")) {
			return true
		}
		valid, rank := true, 0
		ok := hits.children('[', func(_ string, hit span) {
			if !valid {
				return
			}
			fields, unique := hit.object()
			if !unique || fields.text("ref") == "" || fields.text("kind") == "" && fields.text("source") == "" {
				valid = false
				return
			}
			if memory != nil && (memory.For(fields.text("ref")).Protected() || memory.For(fields.text("original_ref")).Protected()) {
				v.protect(x.id)
				valid = false
				return
			}
			for key := range fields {
				switch key {
				case "ref", "original_ref", "kind", "source", "title", "snippet", "tool", "line", "offset":
				default:
					valid = false
					return
				}
			}
			s := fields["snippet"]
			if len(s.data) < 2 || s.data[0] != '"' {
				valid = false
				return
			}
			if rank > 0 && len(s.data) > 2 {
				out.Write(raw[last:s.at])
				out.WriteString(`""`)
				last = s.at + len(s.data)
			}
			rank++
		})
		return ok && valid
	}
	root := span{data: raw}
	if strings.HasSuffix(name, "_batch") {
		var request struct {
			Items []json.RawMessage `json:"items"`
		}
		if json.Unmarshal([]byte(x.args), &request) != nil || len(request.Items) == 0 {
			return ""
		}
		fields, ok := root.object()
		if !ok || len(fields) != 1 {
			return ""
		}
		valid, count := true, 0
		ok = fields["results"].children('[', func(_ string, row span) {
			if !valid {
				return
			}
			result, unique := row.object()
			for k := range result {
				if k != "hits" && k != "truncated" {
					valid = false
					return
				}
			}
			if flag := result["truncated"].data; flag != nil && !bytes.Equal(flag, []byte("true")) && !bytes.Equal(flag, []byte("false")) {
				valid = false
				return
			}
			valid = unique && keepHits(result["hits"])
			count++
		})
		if !ok || !valid || count != len(request.Items) {
			return ""
		}
	} else if !keepHits(root) {
		return ""
	}
	if last == 0 {
		return ""
	}
	out.Write(raw[last:])
	return searchPreview + out.String()
}

// Multiline samples use the standard excerpt envelope so the replay guard
// and final prompt accounting both recognize a recoverable pointer.
func historyPointer(ref, tool, preview string) []byte {
	var text string
	if strings.ContainsRune(preview, '\n') {
		text = archive.ToolExcerpt(ref, tool, preview)
	} else {
		text = pointer(ref, tool, preview)
	}
	value, _ := json.Marshal(text)
	return value
}

func (v *Views) prepareHistory(ctx context.Context, r request, p Policy) error {
	if !(p.CompactSearchHistory || p.CompactJSONHistory) || strings.TrimSpace(r.task) == "" || !r.ready {
		return nil
	}
	type candidate struct {
		x              *exchange
		proof, preview string
	}
	var candidates []candidate
	var entries []archive.Original
	// Neither side of a duplicate pair can double as a sampled result.
	var reserved map[string]bool
	if p.CompactJSONHistory && len(v.repeated) != 0 {
		reserved = make(map[string]bool, len(v.repeated)*2)
		for id, d := range v.repeated {
			reserved[id], reserved[d.group.newer] = true, true
		}
	}
	for _, x := range r.results[:v.historyEnd(r)] {
		if x.typ != "function_call" || len(x.output.data) < 2048 || v.byID[x.id].value != nil || reserved[x.id] || v.protected[x.id] || v.history[x.id].value != nil {
			continue
		}
		qualified := x.qualifiedTool()
		name := strings.TrimPrefix(qualified, "functions.")
		search := false
		switch name {
		case "foldport_search", "foldport_search_batch", "search_context", "search_context_batch":
			if !p.CompactSearchHistory {
				continue
			}
			search = true
		default:
			if !p.CompactJSONHistory || p.excludes(name) || !jsonHistoryTool(name, x.args) {
				continue
			}
		}
		if p.excludedByConfig(name) || qualified != name && p.excludedByConfig(qualified) || name == v.tool {
			continue
		}
		o, ok := x.original()
		if !ok {
			continue
		}
		text, ok := plainText(o)
		if !ok || len(text) < 2048 || len(text) > 128<<10 {
			continue
		}
		var preview string
		if search {
			preview = v.searchReceipt(x, name, text, p.Memory)
		} else {
			preview = jsonHistoryPreview(text)
		}
		if preview == "" {
			continue
		}
		// Every content-addressed reference has the same encoded length.
		value := historyPointer("fp_AAAAAAAAAAAAAAAAAAAAAA", v.tool, preview)
		if len(value)*4 > len(x.output.data)*3 || promptstats.Weight(value) >= promptstats.Weight(x.output.data) {
			continue
		}
		candidates = append(candidates, candidate{x, x.proof(o), preview})
		if search {
			// A search receipt must not become evidence for its own next lookup.
			o.Kind = "fold"
		}
		entries = append(entries, o)
	}
	if len(entries) == 0 {
		return nil
	}
	refs, err := v.store.PutBatch(ctx, v.session, entries, v.ttl)
	if err != nil {
		return err
	}
	if v.history == nil {
		v.history = make(map[string]replacement, len(refs))
	}
	for i, c := range candidates {
		if p.Memory.For(refs[i]).Protected() {
			v.protect(c.x.id)
			continue
		}
		if !sameEntry(ctx, v.store, v.session, refs[i], entries[i]) {
			continue
		}
		value := historyPointer(refs[i], v.tool, c.preview)
		v.history[c.x.id] = replacement{proof: c.proof, ref: refs[i], value: value}
	}
	return nil
}
