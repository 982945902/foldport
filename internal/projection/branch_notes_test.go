package projection

import "testing"

func TestBranchNotesStayOutOfCapture(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"which runtime?"},{"role":"user","content":[{"type":"input_text","text":"[Foldport branch notes]\nPrevious runtime"}]}]}`)
	turn, err := parse(body, false)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Question() != "which runtime?" || len(turn.sources) != 1 || turn.sources[0].text != "which runtime?" {
		t.Fatalf("recalled notes became a new question or new evidence: %q %+v", turn.Question(), turn.sources)
	}
}
