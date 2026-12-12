package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"foldport/internal/ompwire"
	"foldport/internal/provider"
	"foldport/internal/textunit"
)

func TestSemanticGrounding(t *testing.T) {
	const sentence = "重放实验确定 queue_limit 的最终值为 512。"
	const prefix = "合成样例𠮷。"
	const source = `[{"type":"function_call_output","output":"We prefer Delta because it works."},{"role":"assistant","content":[{"type":"output_text","text":"` + prefix + sentence + `"}]}]`
	const candidate = `{"subject":"queue_limit","value":"512"}`
	parse := func(candidates, input string) []proposal {
		t.Helper()
		text, rows, err := semanticAnswer(`{"summary":"valid handoff","facts":`+candidates+`}`, input)
		if err != nil || text != "valid handoff" {
			t.Fatalf("bad auxiliary suggestions broke the summary: %v", err)
		}
		return rows
	}
	got := parse(`[42,`+candidate+`]`, source)
	if len(got) != 1 || got[0].match.Item != 1 || got[0].match.Part != 0 || got[0].match.Quote != [2]int{textunit.Len(prefix), textunit.Len(prefix + sentence)} || len(got[0].match.Digest) != 20 {
		t.Fatalf("wrong UTF-16 coordinates: %+v", got)
	}
	for _, bad := range []string{`false`, `[{}]`, `[` + strings.Replace(candidate, "512", "12", 1) + `]`,
		`[` + strings.Replace(candidate, `"subject"`, `"kind":"constraint","subject"`, 1) + `]`,
		`[` + strings.ReplaceAll(candidate, "512", "1024") + `]`,
		`[{"subject":"Delta","value":"works"}]`, `[{"subject":"queue_limit","value":"REJECTED"}]`} {
		if rows := parse(bad, source); len(rows) != 0 {
			t.Fatal("unverified suggestion survived")
		}
	}
	for _, unsafe := range []string{strings.Replace(source, `"assistant"`, `"user"`, 1), strings.Replace(source, prefix, "如果", 1), strings.Replace(source, prefix, "```\\n", 1), strings.Replace(source, prefix, sentence, 1)} {
		if rows := parse(`[`+candidate+`]`, unsafe); len(rows) != 0 {
			t.Fatal("used a question, code block or user input as assistant evidence")
		}
	}
	for _, text := range []string{"The queue_limit option was not rejected.", "部署中 queue_limit 并未被排除。"} {
		if rows := parse(`[{"subject":"queue_limit","value":"REJECTED"}]`, strings.Replace(source, sentence, text, 1)); len(rows) != 0 {
			t.Fatal("converted a negation into a rejection")
		}
	}
	for _, decimal := range []string{"512.5", "0.512"} {
		if rows := parse(`[`+candidate+`]`, strings.Replace(source, "512", decimal, 1)); len(rows) != 0 {
			t.Fatal("accepted a numeric fragment as the original value")
		}
	}
	if _, _, err := semanticAnswer(`{"facts":[]}`, source); err == nil {
		t.Fatal("invalid envelope replaced original data")
	}
}

func TestSemanticCorroboration(t *testing.T) {
	const origin = `[{"role":"assistant","content":"由于乱序，团队放弃 Atlas。"}]`
	_, facts, err := semanticAnswer(`{"summary":"Rejected Atlas due to ordering.","facts":[{"subject":"Atlas","value":"REJECTED"}]}`, origin)
	if err != nil || len(facts) != 1 {
		t.Fatal("missing grounded original")
	}
	for _, tc := range []struct {
		summary, source string
		want            int
	}{
		{"Atlas was ultimately not adopted.", "复测仍然会打乱顺序，所以最终没有采用 Atlas。", 1},
		{"Atlas was ultimately not adopted.", "复测通过，团队选择 Atlas。", 0},
		{"The team continued with Atlas.", "团队排除了 Atlas。", 0},
		{"Atlas was not rejected.", "团队排除了 Atlas。", 0},
	} {
		parts := []summaryPart{{summary: "Rejected Atlas due to ordering."}, {summary: tc.summary}}
		spans := []semanticSpan{{slot: 0, facts: facts}, {slot: 1, source: fmt.Appendf(nil, `{"role":"assistant","content":%q}`, tc.source)}}
		corroborate(parts, spans)
		if len(parts[1].candidates) != tc.want {
			t.Fatalf("summary/source disagreement: %q %q", tc.summary, tc.source)
		}
	}
}

func TestSemanticPublication(t *testing.T) {
	const quote = "Delta was ruled out after it reordered results."
	const summary = "The team ruled out Delta on ordering grounds and retained its earlier queue implementation."
	const answer = `{"summary":"` + summary + `","facts":[{"subject":"Delta","value":"REJECTED"}]}`
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var ask struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&ask); err != nil || len(ask.Messages) != 2 || !strings.Contains(ask.Messages[0].Content, `"facts"`) || !strings.Contains(ask.Messages[1].Content, quote) || strings.Contains(ask.Messages[1].Content, "protected") {
			t.Error("candidate extraction changed the source range or bypassed shared prompting")
		}
		if strings.Contains(ask.Messages[1].Content, "undersized sample") {
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, strings.Replace(answer, summary, "Too short.", 1))
			return
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, answer)
	}))
	defer model.Close()
	ctx := context.Background()
	store := triggerStore(t)
	p := DefaultPolicy()
	p.Author, p.TriggerBytes, p.BlockBytes = "model", 512, 256
	s, err := NewSummarizer(SummarizerConfig{ModelSpec: provider.ModelSpec{URL: model.URL, Model: "test"}}, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := fmt.Sprintf(`{"role":"assistant","content":%q}`, quote+"\n"+strings.Repeat("older line ", 140))
	wire := []byte(`{"input":[{"role":"user","content":"begin"},` + old + `,{"role":"user","content":"protected"},{"role":"assistant","content":"protected"}]}`)
	project := func(owner, lineage string, body []byte) ([]byte, []ompwire.Candidate) {
		t.Helper()
		p.Learning = &ompwire.Learning{Lineage: lineage}
		out, _, err := s.Project(ctx, store, owner, 0, body, p)
		if err != nil {
			t.Fatal(err)
		}
		s.wg.Wait()
		return out, p.Learning.Candidates
	}
	if out, got := project("session", "main", wire); len(got) != 0 || !bytes.Equal(out, wire) {
		t.Fatal("worker published before commit")
	}
	shifted := bytes.Replace(wire, []byte(`"input":[`), []byte(`"input":[{"role":"developer","content":"preface"},`), 1)
	out, got := project("session", "main", shifted)
	if calls.Load() != 1 || !bytes.Contains(out, []byte(summary)) || bytes.Contains(out, []byte(`"facts"`)) || len(got) != 1 || got[0].Kind != "rejected" || got[0].Item != 2 || got[0].Part != -1 {
		t.Fatalf("failed to rebind a candidate to the published position: %+v", got)
	}
	original, err := Expand(ctx, store, "session", got[0].Ref)
	if err != nil || len(original) != 1 || string(original[0]) != old {
		t.Fatal("candidate does not recover its exact archive source")
	}
	if again, duplicate := project("session", "main", shifted); len(duplicate) != 0 || !bytes.Equal(again, out) || calls.Load() != 1 {
		t.Fatal("replay created another observation or model call")
	}
	project("fork", "main", wire)
	if out, stale := project("fork", "sibling", wire); !bytes.Equal(out, wire) || len(stale) != 0 {
		t.Fatal("sibling inherited another branch's candidate")
	}
	short := bytes.Replace(wire, []byte("older line"), []byte("undersized sample"), 1)
	project("short", "main", short)
	if out, invalid := project("short", "main", short); len(invalid) != 0 || !bytes.Equal(short, out) {
		t.Fatal("suggestions from a rejected short summary escaped without a committed fold")
	}
}
