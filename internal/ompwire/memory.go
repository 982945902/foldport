package ompwire

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
)

const MemoryHeader = "X-Foldport-Omp-Memory"
const BranchNoteHeader = "X-Foldport-Omp-Branch-Note"
const BranchNotesHeader = "[Foldport branch notes]\n"

// Only categories and exact archive identities cross the transport boundary.
// A note's free text, key and arbitrary evidence strings are never instructions.
type NoteKinds uint8

const (
	Constraint NoteKinds = 1 << iota
	Open
	Decision
	Rejected
	Milestone
	Consumed
)

func (k NoteKinds) Protected() bool { return k&(Constraint|Open) != 0 }
func (k NoteKinds) Settled() bool {
	return !k.Protected() && k&(Decision|Rejected|Milestone|Consumed) != 0
}

// Memory is scoped to one authenticated main request. Never look up state by
// session alone: sibling branches can have different notes for the same ref.
type Memory struct {
	Kinds    NoteKinds
	Evidence map[string]NoteKinds
	Revision string
}

func (m *Memory) For(ref string) NoteKinds {
	if m == nil {
		return 0
	}
	return m.Evidence[ref]
}

// BranchMemory is called only for a verified native owner. Ignore the entire
// optional signal on malformed input, including a truncated protection hint.
func BranchMemory(h http.Header, session string) *Memory {
	raw := h.Values(MemoryHeader)
	if len(raw) != 1 || len(raw[0]) > 1024 {
		return nil
	}
	kind := h.Values("X-Foldport-Request-Kind")
	branch, ok := HandoffBranch(h, session)
	if !ok || len(kind) != 1 || kind[0] != "main" || len(h.Values("X-Foldport-Stateless")) != 0 {
		return nil
	}
	version, rest, _ := strings.Cut(raw[0], " ")
	edit, rest, ok := strings.Cut(rest, " ")
	if !ok || version != "v1" || !ValidEntryID(edit) {
		return nil
	}
	m := &Memory{}
	for count := 0; ; count++ {
		if count >= 24 {
			return nil
		}
		field, tail, more := strings.Cut(rest, " ")
		name, ref, linked := strings.Cut(field, ":")
		var k NoteKinds
		switch name {
		case "constraint":
			k = Constraint
		case "open":
			k = Open
		case "decision":
			k = Decision
		case "rejected":
			k = Rejected
		case "milestone":
			k = Milestone
		case "consumed":
			if !linked {
				return nil
			}
			k = Consumed
		default:
			return nil
		}
		if linked {
			if len(ref) != 25 || !strings.HasPrefix(ref, "fp_") || !ValidEntryID(ref) {
				return nil
			}
			if m.Evidence == nil {
				m.Evidence = make(map[string]NoteKinds)
			}
			m.Evidence[ref] |= k
		}
		m.Kinds |= k
		if !more {
			break
		}
		rest = tail
	}
	// Bind replay to the journal revision and ancestry, not the advancing tip.
	digest := sha256.Sum256([]byte(branch.Lineage + "/" + branch.Boundary + "/" + raw[0]))
	m.Revision = base64.RawURLEncoding.EncodeToString(digest[:16])
	return m
}
