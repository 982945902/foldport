package ompwire

import (
	"net/http"
	"strings"
	"testing"
)

func TestBranchMemoryScope(t *testing.T) {
	const ref = "fp_AAAAAAAAAAAAAAAAAAAAAA"
	const signal = "v1 edit7 consumed:" + ref + " open:" + ref + " rejected"
	h := make(http.Header)
	h.Set("X-Foldport-Request-Kind", "main")
	h.Set("X-Foldport-Session", "owner")
	h.Set("X-Foldport-Omp-Tip", "leaf")
	h.Set("X-Foldport-Omp-Lineage", "root")
	h.Set(MemoryHeader, signal)
	first := BranchMemory(h, "owner")
	if first == nil || !first.For(ref).Protected() || first.For(ref).Settled() || first.For("unknown") != 0 || BranchMemory(h, "other") != nil {
		t.Fatal("failed to scope protected evidence to the current session")
	}
	h.Set("X-Foldport-Omp-Tip", "next")
	if BranchMemory(h, "owner").Revision != first.Revision {
		t.Fatal("ordinary append invalidated a replay")
	}
	h.Set("X-Foldport-Omp-Lineage", "sibling")
	if BranchMemory(h, "owner").Revision == first.Revision {
		t.Fatal("sibling reused a replay")
	}
	for _, invalid := range []string{"v1 x consumed", "v1 x consumed:fp_short", "v1 x consumed:" + ref + " open:bad", "v1 x instructions", "v2 x constraint", "v1 x" + strings.Repeat(" open", 25)} {
		h.Set(MemoryHeader, invalid)
		if BranchMemory(h, "owner") != nil {
			t.Fatal("partly applied an invalid signal")
		}
	}
	h.Set(MemoryHeader, signal)
	h.Add(MemoryHeader, signal)
	if BranchMemory(h, "owner") != nil {
		t.Fatal("multiple headers accepted")
	}
	h.Set(MemoryHeader, signal)
	h.Set("X-Foldport-Request-Kind", "advisor")
	if BranchMemory(h, "owner") != nil {
		t.Fatal("advisor inherited main memory")
	}
}
