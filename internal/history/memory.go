package history

import (
	"strings"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
)

func (p Policy) memoryRevision() string {
	var revision string
	if p.Memory != nil {
		revision = p.Memory.Revision
	}
	if p.Learning != nil {
		return revision + "/" + p.Learning.Lineage + "/" + p.compactionBoundary
	}
	return revision
}

// Hints can change which details to keep, never what is true. Only fixed
// instructions enter a developer notice or the background model's prompt.
func (p Policy) memoryGuide() string {
	if p.Memory == nil {
		return ""
	}
	kinds := p.Memory.Kinds
	var b strings.Builder
	if kinds&ompwire.Constraint != 0 {
		b.WriteString(" Keep exact limits, scope and later corrections.")
	}
	if kinds&ompwire.Open != 0 {
		b.WriteString(" Retain unresolved errors, reproduction details and remaining checks.")
	}
	if kinds&(ompwire.Decision|ompwire.Rejected) != 0 {
		b.WriteString(" Keep decision rationale and why alternatives were rejected, omitting repeated debate.")
	}
	if kinds&(ompwire.Milestone|ompwire.Consumed) != 0 {
		b.WriteString(" Condense repetitive logs to verified outcomes and evidence, retaining failures.")
	}
	b.WriteString(" Use only facts in each source range.")
	return b.String()
}

func (p Policy) protects(first, past int) bool {
	if len(p.MemoryItems) == 0 {
		return false
	}
	for i := first; i < past; i++ {
		if p.MemoryItems[i].Protected() {
			return true
		}
	}
	return false
}

// Keep placements and grants intact. A new citation can reopen evidence
// inside an already committed range. Never offer its neighbours as a second,
// overlapping fold while that range is temporarily shown in full.
func (p Policy) visibleFolds(committed []archive.FoldView) []archive.FoldView {
	for i, v := range committed {
		if !p.protects(v.First, v.Past) {
			continue
		}
		out := make([]archive.FoldView, i, len(committed)-1)
		copy(out, committed[:i])
		for _, other := range committed[i+1:] {
			if !p.protects(other.First, other.Past) {
				out = append(out, other)
			}
		}
		return out
	}
	return committed
}

func (p Policy) settled(first, past int) bool {
	if len(p.MemoryItems) != 0 {
		for i := first; i < past; i++ {
			if p.MemoryItems[i].Settled() {
				return true
			}
		}
	}
	return false
}
