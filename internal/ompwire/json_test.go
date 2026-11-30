package ompwire

import (
	"reflect"
	"strings"
	"testing"
)

func TestChildrenPreservesWireValues(t *testing.T) {
	input := []byte("{\n \"escaped\\u006bey\" : 1.00e-1, \"x\" : {\"a\":1,\"a\":2}, \"x\" : [null, \"\\ud800\"], \"\xff\" : \"\xff\" } \n")
	var keys, values []string
	if !Children(input, '{', func(key string, offset int, value []byte) {
		if len(value) == 0 || offset != strings.LastIndex(string(input), string(value)) || &value[0] != &input[offset] {
			t.Fatalf("field %q does not reference its original bytes at offset %d", key, offset)
		}
		keys = append(keys, key)
		values = append(values, string(value))
	}) {
		t.Fatal("legacy-compatible Responses object was rejected")
	}
	if want := []string{"escapedkey", "x", "x", "\ufffd"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %q, want %q", keys, want)
	}
	if want := []string{`1.00e-1`, `{"a":1,"a":2}`, `[null, "\ud800"]`, "\"\xff\""}; !reflect.DeepEqual(values, want) {
		t.Fatalf("values = %q, want %q", values, want)
	}
}

func TestChildrenRejectsMalformedValues(t *testing.T) {
	for _, input := range []string{`[1,]`, `[1}`, `{"x":1} trailing`, `{"x":[1,]}`, `{"x":"\q"}`, `{"x" 1}`, `{"x":`} {
		if Children([]byte(input), input[0], func(string, int, []byte) {}) {
			t.Errorf("accepted malformed JSON %q", input)
		}
	}
}

func TestStripHostPreservesRetainedFields(t *testing.T) {
	input := []byte(`{"biliJevHostSession":"first", "input" : [ {"type":"message"} ], "biliJevHostSession":"second", "unknown":1.00e-1,"biliJevCcr":null}`)
	got, host, err := StripHost(input)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{ "input" : [ {"type":"message"} ], "unknown":1.00e-1}`; string(got) != want {
		t.Fatalf("forwarded bytes = %q, want %q", got, want)
	}
	if host.owner != "" || !host.optOut {
		t.Fatalf("duplicate owner or opt-out incorrectly decoded: %+v", host)
	}
}
