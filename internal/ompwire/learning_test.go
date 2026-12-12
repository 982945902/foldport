package ompwire

import (
	"net/http"
	"strings"
	"testing"
)

func TestLearningRequiresMainOwner(t *testing.T) {
	host := Host{owner: "owner"}
	h := make(http.Header)
	for name, value := range map[string]string{"X-Bili-Plugin": "omp", "X-Bili-Host-Recovery-Owner": "omp", "X-Bili-Plugin-Conversation": "owner", "X-Foldport-Session": "owner", "X-Foldport-Request-Kind": "main", "X-Foldport-Omp-Tip": "tip", "X-Foldport-Omp-Lineage": "root", LearnHeader: "v1"} {
		h.Set(name, value)
	}
	learn := func(headers http.Header) *Learning {
		branch, _ := HandoffBranch(headers, "owner")
		return host.LearningFor(headers, "owner", branch)
	}
	for _, key := range []string{LearnHeader, "X-Foldport-Session", "X-Bili-Plugin-Conversation", "X-Foldport-Omp-Tip", "X-Foldport-Omp-Lineage", "X-Foldport-Request-Kind"} {
		missing := h.Clone()
		missing.Del(key)
		if learn(missing) != nil {
			t.Fatalf("accepted without %s", key)
		}
	}
	bad := h.Clone()
	bad.Add(LearnHeader, "v1")
	if learn(bad) != nil {
		t.Fatal("accepted duplicate opt-in")
	}
	if learning := learn(h); learning == nil || learning.Lineage != "root" {
		t.Fatal("rejected valid owner")
	}
	StripHeaders(h)
	for k := range h {
		if strings.EqualFold(k, LearnHeader) || strings.EqualFold(k, CandidatesHeader) {
			t.Fatal("private fields escaped")
		}
	}
}
