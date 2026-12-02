package main

import "testing"

func TestOpenOMPSessionOwners(t *testing.T) {
	const (
		lockOnly = "01a21194-0719-7611-99ce-acbf11ba8f4d"
		both     = "01a206f5-a1d3-7238-b102-80bd6cf08ea9"
		legacy   = "01a2086b-d86a-776a-81d5-7c84e4a79a31"
		advisor  = "01a216c1-9741-77bf-ab6c-958eeae54dcd"
		agent    = "n/Users/me/.omp/agent/sessions/--tmp--/2026-12-02T00-00-00Z_"
		lock     = "n/Users/me/.omp/run/session-owners/"
	)
	byKey := map[string]*session{
		sessionKey(lockOnly): {},
		sessionKey(both):     {},
		sessionKey(legacy):   {},
		sessionKey(advisor):  {},
	}
	applyOpenOMP("p62360\n"+lock+lockOnly+".lock\n"+lock+both+".lock\n"+
		"p12345\n"+agent+both+".jsonl\n"+agent+legacy+".jsonl\n"+agent+advisor+"/__advisor.jsonl\n", byKey)

	for id, pid := range map[string]int{lockOnly: 62360, both: 62360, legacy: 12345} {
		if s := byKey[sessionKey(id)]; s.PID != pid || !s.OMP || s.ID != id {
			t.Errorf("session %s: got %+v, want an OMP session with PID %d", id, s, pid)
		}
	}
	if s := byKey[sessionKey(advisor)]; s.PID != 0 {
		t.Errorf("advisor transcript alone marked its parent as running: %+v", s)
	}
}
