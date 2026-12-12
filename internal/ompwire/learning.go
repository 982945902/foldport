package ompwire

import (
	"encoding/json"
	"net/http"
)

const (
	LearnHeader      = "X-Foldport-Omp-Learn"
	CandidatesHeader = "X-Foldport-Omp-Candidates"
	MaxCandidates    = 6
)

// Candidate locates an exact assistant statement in the originating request.
// Offsets are half-open UTF-16 pairs, relative to the content part for Quote
// and to the quote for Subject and Value. No model-generated prose is sent.
type Candidate struct {
	Ref     string `json:"ref"`
	Kind    string `json:"kind"`
	Item    int    `json:"item"`
	Part    int    `json:"part"`
	Quote   [2]int `json:"quote"`
	Subject [2]int `json:"subject"`
	Value   [2]int `json:"value"`
	Digest  string `json:"digest"`
}

type Learning struct {
	Lineage    string
	Candidates []Candidate
}

// LearningFor requires a main-session opt-in even when the branch has no
// existing notes. Replayed or synthesized user messages cannot opt in.
func (h Host) LearningFor(headers http.Header, session string, branch Branch) *Learning {
	flag := headers.Values(LearnHeader)
	if len(flag) != 1 || flag[0] != "v1" || branch.Lineage == "" {
		return nil
	}
	kind := headers.Values("X-Foldport-Request-Kind")
	if len(kind) != 1 || kind[0] != "main" || len(headers.Values("X-Foldport-Stateless")) != 0 || !h.Owns(headers, session) {
		return nil
	}
	return &Learning{Lineage: branch.Lineage}
}

func (l *Learning) WriteHeader(header http.Header) {
	if l != nil && len(l.Candidates) != 0 {
		data, _ := json.Marshal(l.Candidates)
		header.Set(CandidatesHeader, string(data))
	}
}
