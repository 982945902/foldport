package main

import (
	"context"
	"encoding/json"
	"fmt"
	"foldport/internal/promptstats"
	"os"
	"strings"
	"testing"
)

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
	read := func() diagnosis { return d.diagnose(context.Background(), "s", steps)[steps[1].ID] }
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
	if len(d.diagnose(context.Background(), "another", steps)) > 0 {
		t.Fatal("cross-session trace")
	}
	if d.diagnose(context.Background(), "s", steps[1:])[steps[1].ID].Egress != nil {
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
