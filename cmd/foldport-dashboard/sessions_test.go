package main

import (
	"strings"
	"testing"
	"time"
)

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
	applyOpenOMP("p62360\ncomp\n"+lock+lockOnly+".lock\n"+lock+both+".lock\n"+
		"p12345\nc19.8.9\nftxt\nn/Users/me/Library/Application Support/Tern/omp/versions/19.8.9\nf12\n"+
		agent+both+".jsonl\n"+agent+legacy+".jsonl\n"+agent+advisor+"/__advisor.jsonl\n"+
		"p23456\nc19.8.9\nftxt\nn/other/versions/19.8.9\nf12\nn/tmp/omp/versions/19.8.9\n"+agent+legacy+".jsonl\n"+lock+advisor+".lock\n", byKey)

	for id, pid := range map[string]int{lockOnly: 62360, both: 62360, legacy: 12345} {
		if s := byKey[sessionKey(id)]; s.PID != pid || !s.OMP || s.ID != id {
			t.Errorf("session %s: got %+v, want an OMP session with PID %d", id, s, pid)
		}
	}
	if s := byKey[sessionKey(advisor)]; s.PID != 0 {
		t.Errorf("advisor transcript alone marked its parent as running: %+v", s)
	}
}

func TestOpenOMPKeepsRecentObservationOnFailure(t *testing.T) {
	const id = "01a21194-0719-7611-99ce-acbf11ba8f4d"
	key := sessionKey(id)
	at := time.Date(2026, time.December, 2, 10, 30, 0, 0, time.UTC)
	first := overview{Sessions: []*session{{Key: key, ID: id, OMP: true, PID: 62360}}}
	first.setOMPObservation(nil, nil, true, at)

	rows := map[string]*session{key: {Key: key}}
	var unavailable overview
	unavailable.setOMPObservation(rows, &first, false, at.Add(snapshotInterval))
	if !unavailable.OMPObserved || rows[key].PID != 62360 || !rows[key].OMP || rows[key].ID != id {
		t.Fatalf("a temporary probe failure hid the running session: %+v, %+v", unavailable, rows[key])
	}
	if !unavailable.ompObservedAt.Equal(at) || len(unavailable.Issues) != 1 || !strings.Contains(unavailable.Issues[0], "10:30:00") {
		t.Fatalf("the fallback must report the original scan time: %+v", unavailable)
	}
	unavailable.Sessions = []*session{rows[key]}

	rows = map[string]*session{key: {Key: key, ID: id, OMP: true}}
	var expired overview
	expired.setOMPObservation(rows, &unavailable, false, at.Add(ompObservationMaxAge))
	if expired.OMPObserved || rows[key].PID != 0 {
		t.Fatalf("repeated failures extended the cached running state: %+v, %+v", expired, rows[key])
	}

	var recovered overview
	recovered.setOMPObservation(rows, &unavailable, true, at.Add(2*snapshotInterval))
	if !recovered.OMPObserved || rows[key].PID != 0 || len(recovered.Issues) != 0 {
		t.Fatalf("a successful scan with no owner must clear the old PID: %+v, %+v", recovered, rows[key])
	}
}
