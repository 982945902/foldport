package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func TestSummaryReplayRequiresCompleteMatchingReceipt(t *testing.T) {
	ctx, store := context.Background(), triggerStore(t)
	p := DefaultPolicy()
	p.Author, p.TriggerBytes, p.BlockBytes, p.KeepRecent = "model", 100, 100, 1
	p.QuietReceipts = true
	const session = "full-summary-replay"
	const topic = "First finding"
	const summary = "The first investigation linked the migration failure to an incomplete deployment."
	const other = "The second investigation captured the owner and exact validation command for handoff."
	old := strings.Repeat("first original evidence ", 60)
	older := strings.Repeat("second original evidence ", 60)
	base := fmt.Sprintf(`{"input":[{"role":"user","content":"begin"},{"role":"assistant","content":%q},{"role":"user","content":"keep this boundary"},{"role":"assistant","content":%q},{"role":"user","content":"continue"}`, old, older)
	wire := func(prefix string, tail ...string) []byte {
		if len(tail) > 0 {
			prefix += "," + strings.Join(tail, ",")
		}
		return []byte(prefix + `]}`)
	}
	withTool := strings.Replace(base, `{"input":`, `{"tools":[{"type":"function","name":"foldport_submit_summary","description":"Foldport history"}],"input":`, 1)
	nudged, err := Project(ctx, store, session, 0, wire(withTool), p)
	if err != nil {
		t.Fatal(err)
	}
	ids := regexp.MustCompile(`o_[A-Za-z0-9_-]{11}`).FindAllString(string(nudged), -1)
	if len(ids) != 2 {
		t.Fatalf("expected two independent offers, got %v", ids)
	}
	firstRef, err := SubmitSummary(ctx, store, session, 0, p, ids[0], topic, summary)
	if err != nil {
		t.Fatal(err)
	}
	secondRef, err := SubmitSummary(ctx, store, session, 0, p, ids[1], "", other)
	if err != nil {
		t.Fatal(err)
	}
	argument := func(id, text, topic string) string {
		return fmt.Sprintf(`{"offer_id":%q,"summary":%q,"topic":%q}`, id, text, topic)
	}
	result := func(id, ref string) string {
		return fmt.Sprintf(`{"offer_id":%q,"ref":%q}`, id, ref)
	}
	call := func(entries ...string) string {
		args := `{"summaries":[` + strings.Join(entries, ",") + `]}`
		return fmt.Sprintf(`{"type":"function_call","call_id":"call_replay","name":"foldport_submit_summary","arguments":%q}`, args)
	}
	output := func(entries ...string) string {
		receipt := `{"results":[` + strings.Join(entries, ",") + `]}`
		return fmt.Sprintf(`{"type":"function_call_output","call_id":"call_replay","output":%q}`, receipt)
	}
	first := argument(ids[0], summary, topic)
	second := argument(ids[1], other, "")
	oneResult := result(ids[0], firstRef)
	twoResults := output(oneResult, result(ids[1], secondRef))
	batch := call(first, second)
	prior := authoredMessage(secondRef, "Prior archive excerpt", other)
	wrongID := "o_AAAAAAAAAAA"
	changed := strings.Replace(base, old, old+" altered", 1)
	for _, tc := range []struct {
		name string
		base string
		tail []string
		want bool
	}{
		{"verified batch preserves both receipts", base, []string{batch, twoResults}, true},
		{"verified pair preserves earlier reference", base, []string{string(prior), call(first), output(oneResult)}, true},
		{"receipt points to a different live fold", base, []string{call(first), output(result(ids[0], secondRef))}, false},
		{"receipt points to an unrelated offer", base, []string{call(first), output(result(ids[1], firstRef))}, false},
		{"receipt and call agree on an unverified offer", base, []string{call(argument(wrongID, summary, topic)), output(result(wrongID, firstRef))}, false},
		{"submitted text differs from live fold", base, []string{call(argument(ids[0], summary+" More evidence.", topic)), output(oneResult)}, false},
		{"submitted topic differs from live fold", base, []string{call(argument(ids[0], summary, topic+" corrected")), output(oneResult)}, false},
		{"extra receipt evidence", base, []string{call(first), output(strings.TrimSuffix(oneResult, "}") + `,"note":"Keep this evidence"}`)}, false},
		{"mixed success and failure", base, []string{batch, output(oneResult, fmt.Sprintf(`{"offer_id":%q,"error":"rejected","ticket_id":31}`, ids[1]))}, false},
		{"failed receipt", base, []string{call(first), output(fmt.Sprintf(`{"offer_id":%q,"error":"saved evidence unavailable"}`, ids[0]))}, false},
		{"error flagged on otherwise matching receipt", base, []string{call(first), strings.TrimSuffix(output(oneResult), "}") + `,"is_error":true}`}, false},
		{"duplicated receipt", base, []string{call(first), output(oneResult), output(oneResult)}, false},
		{"reused call ID", base, []string{call(first), call(first), output(oneResult)}, false},
		{"receipt precedes call", base, []string{output(oneResult), call(first)}, false},
		{"missing receipt", base, []string{call(first)}, false},
		{"receipt only", base, []string{output(oneResult)}, false},
		{"changed branch no longer renders the fold", changed, []string{call(first), output(oneResult)}, false},
		{"duplicate argument field could carry evidence", base, []string{call(strings.TrimSuffix(first, "}") + fmt.Sprintf(`,"summary":%q}`, summary)), output(oneResult)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Project(ctx, store, session, 0, wire(tc.base, tc.tail...), p)
			if err != nil {
				t.Fatal(err)
			}
			var projected struct{ Input []json.RawMessage }
			if err := json.Unmarshal(out, &projected); err != nil {
				t.Fatal(err)
			}
			tail := projected.Input[len(projected.Input)-len(tc.tail):]
			for i, raw := range tc.tail {
				if !tc.want || !strings.Contains(raw, `"type":"function_call"`) {
					if string(tail[i]) != raw {
						t.Fatalf("wire item %d changed: %s", i, tail[i])
					}
					continue
				}
				if bytes.Contains(tail[i], []byte(summary)) || bytes.Contains(tail[i], []byte(other)) || !bytes.Contains(tail[i], []byte(ids[0])) {
					t.Fatalf("verified call should retain its offer ID without repeating summary text: %s", tail[i])
				}
			}
			if tc.base == base && (!bytes.Contains(out, []byte(firstRef)) || !bytes.Contains(out, []byte(secondRef)) || bytes.Contains(out, []byte(old))) {
				t.Fatal("replay removed committed refs or restored a folded original")
			}
		})
	}
}
