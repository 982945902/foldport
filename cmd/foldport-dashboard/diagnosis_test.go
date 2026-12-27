package main

import (
	"context"
	"encoding/json"
	"fmt"
	"foldport/internal/promptstats"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCacheMissingUsage(t *testing.T) {
	var logs evidenceLogs
	key := sessionKey("s")[:32]
	id := strings.Repeat("b", 24)
	stamp := time.Unix(100, 0)
	var left, right promptstats.Step
	left.ID = "left"
	left.At = stamp
	right.ID = "right"
	right.At = stamp.Add(2 * time.Second)
	steps := []promptstats.Step{left, right}
	input, hit := int64(306158), int64(0)
	logs.traces.rows = map[string]requestEvidence{"right": {Previous: id, At: right.At, Session: key}, id: {Previous: left.ID, Request: id, At: stamp.Add(time.Second), Session: key, Response: "r", Input: &input, Cached: &hit}}
	logs.usage.rows = map[string]transportEvidence{"r": {Session: "s", Uncached: &input, Cached: &hit}}
	if len(logs.missing("s", steps)) != 0 {
		t.Fatal("must prove write failure")
	}
	k, fail := parseTrace([]byte("time record context metrics for request " + id + ": context deadline exceeded"))
	logs.traces.rows[k] = fail
	if rows := logs.missing("s", steps); len(rows) != 1 || rows[0].Input != 306158 || rows[0].Cached != 0 {
		t.Fatal(rows)
	}
	for _, u := range []transportEvidence{{Session: "s", Uncached: &input}, {Session: "other", Uncached: &input, Cached: &hit}, {Session: "s", Uncached: &hit, Cached: &hit}} {
		logs.usage.rows["r"] = u
		if len(logs.missing("s", steps)) != 0 {
			t.Fatal("ambiguous receipt")
		}
	}
}
func TestCacheDiagnosis(t *testing.T) {
	dir := t.TempDir()
	d := dashboard{evalLog: dir + "/trace", magpieUsage: dir + "/usage"}
	steps := []promptstats.Step{{ID: strings.Repeat("a", 24)}, {ID: strings.Repeat("b", 24)}}
	add := func(path, line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err = f.WriteString(line); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"private-one", "private-two"} {
		add(d.evalLog, fmt.Sprintf(`time foldport prefix_trace {"session_hash":%q,"request":%q,"previous":%q,"response_hash":%q,"ingress":{"change":"append"},"egress":{"first_item":748,"change":"replace","to":"fold"}}`+"\n", sessionKey("s")[:32], steps[i].ID, steps[0].ID, sessionKey(id)[:32]))
		add(d.magpieUsage, fmt.Sprintf(`{"session":"s","response_id":%q,"provider":"codex","providerAccount":"secret","up_bytes":%d,"status":200,"ws":true}`, id, i)+strings.Repeat("\n", 1-i))
	}
	var recovered []recoveredUsage
	read := func() diagnosis { return d.diagnose(context.Background(), "s", steps, &recovered)[steps[1].ID] }
	if read().Matched {
		t.Fatal("partial line matched")
	}
	add(d.magpieUsage, "\n")
	v := read()
	if !v.Matched || v.Up == nil || *v.Up != 1 || v.AccountChanged == nil || *v.AccountChanged || v.Egress.First != 748 || v.Ingress.Change != "append" {
		t.Fatalf("unexpected evidence %+v", v)
	}
	data, _ := json.Marshal(v)
	if strings.Contains(string(data), "private") || strings.Contains(string(data), "secret") {
		t.Fatal("private metadata exposed")
	}
	if len(d.diagnose(context.Background(), "another", steps, &recovered)) > 0 {
		t.Fatal("cross-session trace")
	}
	if d.diagnose(context.Background(), "s", steps[1:], &recovered)[steps[1].ID].Egress != nil {
		t.Fatal("missing baseline")
	}
	add(d.magpieUsage, `{"session":"s","response_id":"private-two","status":200}`+"\n")
	if read().Matched {
		t.Fatal("ambiguous response matched")
	}
	if err := os.Rename(d.magpieUsage, d.magpieUsage+".old"); err != nil {
		t.Fatal(err)
	}
	add(d.magpieUsage, `{"session":"other","response_id":"private-two","status":200}`+"\n")
	if read().Matched {
		t.Fatal("foreign response matched")
	}
}
