package jev

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"foldport/internal/archive"
)

func TestRetrievalFeedback(t *testing.T) {
	ctx := context.Background()
	const session = "reader"
	store, err := archive.Open(filepath.Join(t.TempDir(), "feedback.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ref := archive.OriginalRefs(ctx, session)
	page := func(text string) archive.Page {
		id, err := ref(archive.Original{Kind: "tool", Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return archive.Page{Ref: id, Kind: "tool", Text: text, Total: len(text)}
	}
	encode := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	type call struct{ name, args, result string }
	read := func(p archive.Page) call {
		return call{"foldport_retrieve", encode(map[string]any{"ref": p.Ref, "offset": p.Offset}), encode(p)}
	}
	a, b, c := page("one"), page("two"), page("原始证据")
	good := []call{read(a), read(b), read(c)}
	check := func(owner string, calls ...call) RetrievalFeedback {
		t.Helper()
		var wire strings.Builder
		wire.WriteString(`{"tools":[{"type":"function","name":"foldport_retrieve"}],"input":[{"role":"user","content":"review"}`)
		for i, step := range calls {
			fmt.Fprintf(&wire, `,{"type":"function_call","name":%q,"arguments":%q,"call_id":"a%d"},{"type":"function_call_output","call_id":"a%d","output":%q}`, step.name, step.args, i, i, step.result)
		}
		wire.WriteString(`]}`)
		r, err := inspect([]byte(wire.String()), "foldport_retrieve")
		if err != nil || !r.ready {
			t.Fatalf("invalid history: %v", err)
		}
		return r.retrievalFeedback(ctx, store, owner)
	}
	if !check(session, good...).Early || check("other", good...).Early || check(session, good[:2]...).Early {
		t.Fatal("three distinct verified reads must belong to this session")
	}
	batch := call{"foldport_retrieve_batch", fmt.Sprintf(`{"items":[%s,%s,%s]}`, good[0].args, good[1].args, good[2].args),
		fmt.Sprintf(`{"results":[{"page":%s},{"page":%s},{"page":%s}]}`, encode(a), encode(b), encode(c))}
	if check(session, batch).Early || !check(session, batch, read(page("four")), read(page("five"))).Early {
		t.Fatal("successful batch must count as one read")
	}
	if r := check(session, append(good, read(a))...); r.Early || len(r.Protected) != 1 || r.Protected[0] != 8 {
		t.Fatalf("repeated evidence should be kept, got %+v", r)
	}
	refs, err := store.PutBatch(ctx, session, []archive.Original{
		{Kind: "tool", Text: "原始证据abcdef"},
		{Kind: "tool", Text: strings.Repeat("d", 18000)},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	slice := func(index, offset, budget int) archive.Page {
		t.Helper()
		p, err := store.ReadPage(ctx, session, refs[index], offset, budget)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, middle, last := slice(0, 0, 4), slice(0, 3, 6), slice(0, 15, 4)
	if got := check(session, read(first), read(middle), read(last)); got.Early || len(got.Protected) != 0 {
		t.Fatalf("pagination counted as independent or repeated reads: %+v", got)
	}
	if got := check(session, read(first), read(middle), read(b), read(last), read(c)); !got.Early {
		t.Fatalf("verified disjoint pages interrupted the streak: %+v", got)
	}
	if got := check(session, read(first), read(b), read(c), read(slice(0, 0, 9))); got.Early || len(got.Protected) != 1 {
		t.Fatalf("overlapping evidence was not protected: %+v", got)
	}
	if got := check(session, read(slice(1, 0, 8000)), read(slice(1, 8000, 8000)), read(b), read(page(strings.Repeat("z", 385)))); got.Early {
		t.Fatal("continuation bytes escaped the streak budget")
	}
	otherRefs, err := store.PutBatch(ctx, "other", []archive.Original{{Kind: "tool", Text: "原始证据abcdef"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	other := first
	other.Ref = otherRefs[0]
	pages := call{batch.name, fmt.Sprintf(`{"items":[%s,%s]}`, read(first).args, read(middle).args),
		fmt.Sprintf(`{"results":[{"page":%s},{"page":%s}]}`, encode(first), encode(middle))}
	if !check(session, pages, read(a), read(b)).Early || check(session, pages, read(a)).Early {
		t.Fatal("a verified batch of disjoint slices must count once")
	}
	if got := check(session, read(a), read(b), read(slice(1, 0, 8192)), read(slice(1, 8192, 8192))); got.Early {
		t.Fatal("a late continuation must still be charged")
	}
	fake, wrongNext, wrongTotal := middle, middle, middle
	fake.Text, wrongNext.Next, wrongTotal.Total = "一二", 0, middle.Total+1
	partial := page("partial")
	partial.Next = 2
	altered := page("altered")
	altered.Text = "changed"
	search := call{"foldport_search", `{"query":"key"}`, `[{"ref":"a"}]`}
	mixed := call{"foldport_search_batch", `{"items":[{},{}]}`, `{"results":[{"hits":[{"ref":"a"}],"truncated":true},{"hits":[]}]}`}
	if !check(session, append(good, mixed)...).Early || check(session, good[0], mixed, good[1]).Early {
		t.Fatal("a batch with hits is neutral, not a confirmed recovery or a miss")
	}
	for _, tail := range [][]call{
		{read(fake)}, {read(wrongNext)}, {read(wrongTotal)}, {read(other)},
		{read(partial)}, {read(altered)}, {read(page(strings.Repeat("x", 8193)))},
		{{"foldport_search", `{}`, `[]`}}, {search, search}, {{"foldport_expand", `{}`, "missing original"}},
		{{"foldport_search_batch", `{"items":[{},{}]}`, `{"results":[{"hits":[{"ref":"a"}]},{"error":"failed"}]}`}},
		{{batch.name, batch.args, `{"results":[{"error":"failed"},{},{}]}`}},
		{read(page(strings.Repeat("a", 6000))), read(page(strings.Repeat("b", 6000))), read(page(strings.Repeat("c", 6000)))},
	} {
		if got := check(session, append(good, tail...)...); got.Early {
			t.Errorf("unsafe promotion after %s: %+v", tail[0].name, got)
		}
	}
	old := append([]call{}, good...)
	for range 128 {
		old = append(old, call{"read", `{}`, "ok"})
	}
	if check(session, old...).Early {
		t.Fatal("stale history kept the branch aggressive")
	}
}
