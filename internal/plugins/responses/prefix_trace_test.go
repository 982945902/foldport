package responses

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPrefixTraceInterleavedOwners(t *testing.T) {
	var trace prefixTrace
	first := &prefixSample{at: time.Unix(3, 0)}
	trace.owners.Get("work", "one").advance(first)
	for _, key := range [][2]string{{"work", "two"}, {"scratch", "one"}} {
		if trace.owners.Get(key[0], key[1]).advance(&prefixSample{at: time.Unix(4, 0)}) != nil {
			t.Fatal("shared prefix across owners")
		}
	}
	trace.owners.Get("work", "one").advance(&prefixSample{at: time.Unix(2, 0)})
	if trace.owners.Get("work", "one").advance(&prefixSample{at: time.Unix(5, 0)}) != first {
		t.Fatal("late completion replaced the latest prefix")
	}
	for i := 0; i < 40; i++ {
		trace.owners.Get("work", strconv.Itoa(i)).advance(first)
	}
	if trace.owners.Get("work", "one").advance(first) != nil {
		t.Fatal("evicted session inherited another baseline")
	}
}

func TestPrefixTrace(t *testing.T) {
	const first = `{"role":"user","content":"keep"}`
	const old = `{"type":"function_call_output","output":"evidence"}`
	const next = `{"role":"user","content":"next"}`
	shape := func(items ...string) prefixShape {
		return fingerprint([]byte(`{"input":[` + strings.Join(items, ",") + `]}`))
	}
	prior := shape(first, old)
	for _, test := range []struct {
		change  string
		current prefixShape
		item    int
		label   string
	}{
		{"append", shape(first, old, next), 3, "user"},
		{"insert", shape(first, `{"role":"user","content":"[Foldport branch notes]"}`, old, next), 2, "notes"},
		{"remove", shape(old), 1, "result"},
		{"replace", shape(first, `{"type":"function_call_output","output":"[shaken ~42 tokens]"}`), 2, "shake"},
		{"shorten", shape(first), 2, ""},
		{"same", prior, 0, ""},
	} {
		d := comparePrefix(prior, test.current)
		if d.Change != test.change || d.First != test.item || d.To != test.label {
			t.Errorf("%s: %+v", test.change, d)
		}
	}
	if d := comparePrefix(shape(first), shape(`{"role":"user","id":"new-id","content":"keep"}`, next)); d.Payload != "same" || d.Tail != "user" {
		t.Fatalf("metadata-only difference: %+v", d)
	}
	if d := comparePrefix(shape(first), shape(next)); d.Payload != "changed" {
		t.Fatalf("rewritten message: %+v", d)
	}
	base := fingerprint([]byte(`{"model":"m","instructions":"v1","tools":[{},{}],"input":[]}`))
	altered := fingerprint([]byte(`{"model":"m","instructions":"v2","tools":[{},{"name":"private"}],"input":[{"type":"private","role":"private"}],"private":"private"}`))
	d := comparePrefix(base, altered)
	b, err := json.Marshal(d)
	if err != nil || strings.Contains(string(b), "private") || !slices.Equal(d.Controls, []string{"instructions", "tools", "other"}) || d.FirstTool != 2 || d.To != "other" {
		t.Fatalf("unexpected delta %s: %v", b, err)
	}
}
