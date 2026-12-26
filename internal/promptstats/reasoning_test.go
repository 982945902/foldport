package promptstats

import (
	"encoding/json"
	"testing"
)

func TestMeasureReasoning(t *testing.T) {
	first := `{"type":"reasoning", "summary":[{"text":"想"}], "encrypted_content":"x\/\u003dy"}`
	second := `{"encrypted_content":null,"type":"reas\u006fning"}`
	third := `{"type":"reasoning","summary":[]}`
	body := " \n" + `{"type":"response.create","reasoning":{"effort":"high"},"input":[ ` + first + ` ,
		{"type":"message","content":[{"type":"reasoning","encrypted_content":"nested"}]},
		{"type":"function_call","arguments":"{\"type\":\"reasoning\"}","encrypted_content":"other"},
		42, ` + second + `,` + third + ` ],"output":[{"type":"reasoning"}]}` + "\n"
	input := []byte(body)
	got, err := MeasureReasoning(input)
	want := ReasoningStats{Count: 3, Bytes: len(first) + len(second) + len(third), EncryptedBytes: len(`x\/\u003dy`)}
	if err != nil || got != want {
		t.Fatalf("MeasureReasoning = %+v, %v; want %+v", got, err, want)
	}
	if string(input) != body {
		t.Fatal("MeasureReasoning modified the request")
	}
}

func TestMeasureReasoningWithoutItems(t *testing.T) {
	for _, body := range []string{`{}`, `{"input":"hello"}`, `{"input":null}`, `{"input":[]}`, `{"input":[{"role":"user","content":"hello"}]}`} {
		got, err := MeasureReasoning([]byte(body))
		if err != nil || got != (ReasoningStats{}) {
			t.Errorf("MeasureReasoning(%s) = %+v, %v; want zero stats", body, got, err)
		}
	}
	encoded, err := json.Marshal(ReasoningStats{})
	if err != nil || string(encoded) != `{"count":0,"bytes":0,"encryptedBytes":0}` {
		t.Fatalf("stats JSON = %s, %v", encoded, err)
	}
}

func TestMeasureReasoningMalformedBody(t *testing.T) {
	for _, body := range []string{"", `null`, `[]`, `{"input":[{"type":"reasoning"},]}`, `{"input":[{"type":"reasoning"}]} {}`} {
		got, err := MeasureReasoning([]byte(body))
		if err == nil || got != (ReasoningStats{}) {
			t.Errorf("MeasureReasoning(%q) = %+v, %v; want zero stats and an error", body, got, err)
		}
	}
}
