package history

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
)

// The original fold ref always expands straight to the raw Responses items.
// A separate retrieval ref preserves the entire first-level summary. Key the
// rendering by position: identical originals can have different summaries.
type summaryLayer map[int]summaryDisplay

type summaryDisplay struct {
	FullRef string // populated only after archiving the entire summary
	wire    []byte
}

// Message renders the summary at its original position, including its source ref.
func (l summaryLayer) Message(v archive.FoldView) []byte {
	if entry, ok := l[v.First]; ok {
		return entry.wire
	}
	return authoredMessage(v.Ref, v.Topic, v.Summary)
}

const (
	recentSummaries = 4
	excerptBytes    = 320
	minLayerSavings = 64 // estimated tokens after adding the retrieval instruction
)

// LayerSummaries creates a local, recoverable view with a soft token target.
// Keep recent summaries whole unless explicitly consumed. An open issue or
// constraint always wins over a consumed marker on the same evidence.
// Work from oldest to newest with a fixed rendering per summary, so appending
// another turn never changes the wording of an already shortened block.
func LayerSummaries(ctx context.Context, store *archive.Store, session string, views []archive.FoldView, budget int, body []byte, memory *ompwire.Memory) (summaryLayer, error) {
	consume := memory != nil && memory.Kinds&ompwire.Consumed != 0
	if budget <= 0 || len(views) == 0 || len(views) <= recentSummaries && !consume {
		return nil, nil
	}
	var weight int
	layer := make(summaryLayer, len(views))
	for _, v := range views {
		wire := authoredMessage(v.Ref, v.Topic, v.Summary)
		weight += tokenWeight(wire)
		layer[v.First] = summaryDisplay{wire: wire}
	}
	if !consume && promptstats.Tokens(weight) <= budget || !canRetrieveSummary(body) {
		return layer, nil
	}
	type selection struct {
		index   int
		excerpt string
	}
	var selected []selection
	var originals []archive.Original
	shorten := func(i int, v archive.FoldView, excerpt string) {
		if v.Temporary || len(v.Summary) <= excerptBytes {
			return
		}
		original := layer[v.First].wire
		short := summaryDigest(v, exampleRef, excerpt)
		gain := tokenWeight(original) - tokenWeight(short)
		if gain < minLayerSavings*4 || len(short) >= len(original) {
			return
		}
		// The reserved fold kind is excluded from source search and the fold
		// inventory, which already index the original and its full summary.
		originals = append(originals, archive.Original{Kind: "fold", Text: string(original)})
		selected = append(selected, selection{i, excerpt})
		weight -= gain
	}
	if consume {
		for i, v := range views {
			if k := memory.For(v.Ref); k&ompwire.Consumed != 0 && !k.Protected() {
				shorten(i, v, "")
			}
		}
	}
	// Spend the remaining budget on unreviewed work first. Keep original
	// ordering within each tier so exact replays remain stable.
	for _, reviewed := range [...]bool{true, false} {
		if reviewed && (memory == nil || len(memory.Evidence) == 0) {
			continue
		}
		for i, v := range views[:max(0, len(views)-recentSummaries)] {
			if promptstats.Tokens(weight) <= budget {
				break
			}
			k := memory.For(v.Ref)
			if k.Protected() || k&ompwire.Consumed != 0 || k.Settled() != reviewed {
				continue
			}
			shorten(i, v, summaryExcerpt(v.Summary))
		}
	}
	if len(selected) == 0 {
		return layer, nil
	}
	refs, err := store.PutBatch(ctx, session, originals, 0)
	if err != nil {
		return nil, err
	}
	for i, c := range selected {
		v := views[c.index]
		layer[v.First] = summaryDisplay{refs[i], summaryDigest(v, refs[i], c.excerpt)}
	}
	store.RememberArchiveRefs(ctx, session, refs)
	return layer, nil
}

// A request can supply a restricted tool set even when the profile exposes
// retrieval over MCP. Keep full summaries unless the advertised tool is usable.
func canRetrieveSummary(body []byte) bool {
	var tools []declaration
	valid, seen := true, false
	ok := ompwire.Children(bytes.TrimSpace(body), '{', func(key string, _ int, raw []byte) {
		switch key {
		case "tools":
			valid = valid && !seen && json.Unmarshal(raw, &tools) == nil
			seen = true
		case "tool_choice":
			switch string(raw) {
			case "null", `"auto"`, `"required"`:
			default:
				valid = false
			}
		case "context_management":
			valid = valid && string(raw) == "null"
		}
	})
	if !valid || !ok {
		return false
	}
	found := false
	for _, tool := range tools {
		if tool.Name != "foldport_retrieve" {
			continue
		}
		if found || tool.Type != "function" || tool.DeferLoading {
			return false
		}
		found = true
	}
	return found
}

func summaryDigest(v archive.FoldView, ref, excerpt string) []byte {
	if excerpt == "" {
		return authoredMessage(v.Ref, v.Topic, "[Already analyzed. Full summary via foldport_retrieve: "+ref+"]")
	}
	return authoredMessage(v.Ref, v.Topic, "[Excerpt. Full summary via foldport_retrieve: "+ref+"]\n"+excerpt)
}

// Copy complete lines when possible. Use the opening context, one technical
// evidence line, and the final outcome. Gaps are explicit, never synthesized.
func summaryExcerpt(text string) string {
	if len(text) <= excerptBytes {
		return text
	}
	const edge = excerptBytes / 3
	first := bounded(text, edge)
	if i := strings.LastIndexByte(first, '\n'); i >= edge/2 {
		first = first[:i]
	}
	last := len(text) - edge
	for !utf8.RuneStart(text[last]) {
		last++
	}
	if i := strings.IndexByte(text[last:], '\n'); i >= 0 && i < edge/2 {
		last += i + 1
	}
	middle := text[len(first):last]
	var evidence string
	best := 0
	if _, rest, ok := strings.Cut(middle, "\n"); ok {
		for {
			line, tail, ok := strings.Cut(rest, "\n")
			if !ok {
				break
			}
			rest = tail
			line = strings.TrimSpace(line)
			if line == "" || len(line) > excerptBytes-len(first)-(len(text)-last)-10 {
				continue
			}
			score := 0
			for _, chars := range [...]string{"0123456789", "/\\", "`_", "=:"} {
				if strings.ContainsAny(line, chars) {
					score++
				}
			}
			if score > best {
				best, evidence = score, line
			}
		}
	}
	const gap = "\n…\n"
	if evidence != "" {
		return first + gap + evidence + gap + text[last:]
	}
	return first + gap + text[last:]
}
