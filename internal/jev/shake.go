package jev

import (
	"bytes"
	"context"
	"crypto/sha256"
)

const ShakeJournalService = "jev.shake_journal"

// ShakeAttestation confirms that raw is the current journal's exact Shake
// replacement for a result whose original text has the supplied digest.
type ShakeAttestation func(call string, raw []byte, source [32]byte) bool

// ShakeReplay holds the exact pointers rendered for the previous main turn.
// The plugin owns one replay state per group and session under its turn gate.
type ShakeReplay struct {
	Attest   ShakeAttestation
	pointers map[string]forwardedPointer
}

func (s *ShakeReplay) HasPointers() bool { return len(s.pointers) != 0 }

type forwardedPointer struct {
	replacement
	source [32]byte
}

type shakenPointer struct {
	forwardedPointer
	marker [32]byte
}

func (s *ShakeReplay) remember(call string, p forwardedPointer) {
	if s.pointers == nil {
		s.pointers = make(map[string]forwardedPointer)
	}
	s.pointers[call] = p
}

func (x *exchange) matchesShaken(p shakenPointer) bool {
	return x.eligible && !x.ambiguous && x.typ == "function_call" &&
		x.payloadProof("tool", p.source) == p.proof && sha256.Sum256(x.result.data) == p.marker
}

func (v *Views) prepareShake(ctx context.Context, r request, policy Policy) {
	if v.shake == nil || v.shake.Attest == nil {
		return
	}
	for _, x := range r.results {
		prior, ok := v.shake.pointers[x.id]
		if !ok || !bytes.Contains(x.output.data, []byte("[shaken ~")) || policy.Memory.For(prior.ref).Protected() ||
			!v.shake.Attest(x.id, x.result.data, prior.source) {
			continue
		}
		p := shakenPointer{prior, sha256.Sum256(x.result.data)}
		if !x.matchesShaken(p) {
			continue
		}
		entry, err := v.store.Get(ctx, v.session, prior.ref)
		if err != nil || sha256.Sum256([]byte(entry.Text)) != prior.source {
			continue
		}
		if v.shaken == nil {
			v.shaken = make(map[string]shakenPointer)
		}
		v.shaken[x.id] = p
	}
}
