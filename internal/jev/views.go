package jev

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
)

type replacement struct {
	proof string
	value []byte // JSON string containing the recoverable pointer
}

type Views struct {
	armed bool
	tool  string
	byID  map[string]replacement
}

func (v Views) Armed() bool { return v.armed }
func (v Views) Count() int  { return len(v.byID) }

// encoding/json substitutes U+FFFD for invalid UTF-8 and unpaired UTF-16
// surrogates. Do not claim to have recovered a lossy substitution as original.
func restorable(s string, raw []byte) bool {
	if strings.IndexByte(s, 0) >= 0 {
		return false
	}
	if !strings.ContainsRune(s, utf8.RuneError) {
		return true
	}
	if !utf8.Valid(raw) {
		return false
	}
	// This slow path is needed only when the decoded text contains U+FFFD.
	// The JSON decoder has already validated every hex escape's syntax.
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		if unit >= 0xd800 && unit <= 0xdfff {
			if unit >= 0xdc00 || i+7 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

func (x *exchange) original() (archive.Original, bool) {
	if !x.eligible || x.ambiguous {
		return archive.Original{}, false
	}
	if s, ok := x.output.str(); ok {
		return archive.Original{Kind: "tool", Text: s}, s != "" && restorable(s, x.output.data) && !archive.IsToolPointer(s)
	}
	count, plain := 0, true
	ok := x.output.children('[', func(_ string, v span) {
		if !plain {
			return
		}
		part, unique := v.object()
		s, textual := part["text"].str()
		plain = unique && len(part) == 2 && part.text("type") == "input_text" && textual && restorable(s, part["text"].data) && !archive.IsToolPointer(s)
		count++
	})
	if !ok || !plain || count == 0 {
		return archive.Original{}, false
	}
	// The archive holds the array itself, not a concatenation that loses
	// boundaries, escaping, or the exact JSON that was sent by the host.
	return archive.Original{Kind: "tool_parts", Text: string(x.output.data)}, true
}

func (x *exchange) proof(o archive.Original) string {
	// No indexes: an earlier history fold may shift the exchange. Include
	// input and item identities so a recycled call ID cannot borrow a view.
	var payload [sha256.Size]byte
	if o.Kind == "tool_parts" {
		// A later DAG projection may compact RawMessage whitespace or escape
		// HTML. Compare its wire-normalized form at render time; sameEntry
		// still separately requires byte-exact retrieval on every request.
		canonical, _ := json.Marshal(json.RawMessage(x.output.data))
		payload = sha256.Sum256(canonical)
	} else {
		payload = sha256.Sum256([]byte(o.Text))
	}
	meta, _ := json.Marshal([...]any{x.id, x.typ, x.tool, x.callMeta, x.resultMeta, o.Kind,
		sha256.Sum256([]byte(x.args)), payload})
	digest := sha256.Sum256(meta)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func sameEntry(ctx context.Context, s *archive.Store, session, ref string, original archive.Original) bool {
	e, err := s.Get(ctx, session, ref)
	return err == nil && e.Ref == ref && e.Kind == original.Kind && e.Text == original.Text
}

func preview(x *exchange, original string, limit int) string {
	if limit == 0 {
		return ""
	}
	if len(x.args) > 0 && strings.HasPrefix(strings.TrimSpace(x.args), "{") {
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(x.args), &args) == nil {
			for _, k := range [...]string{"command", "cmd", "script", "query", "path", "url"} {
				var s string
				if json.Unmarshal(args[k], &s) == nil && strings.TrimSpace(s) != "" {
					return head(s, limit)
				}
			}
		}
	}
	return head(original, limit)
}

// Prepare records the first view for each supplied host result, not each
// content-addressed ref: two invocations may return identical text. Only the
// latest unviewed batch gets a judgment. All other new results pin FULL.
func Prepare(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, policy Policy, armed bool) (Views, error) {
	if err := policy.Validate(); err != nil {
		return Views{}, err
	}
	if err := ctx.Err(); err != nil {
		return Views{}, err
	}
	r, err := inspect(body, policy.ToolName)
	if err != nil {
		return Views{}, err
	}
	v := Views{armed: armed && r.ready, tool: policy.ToolName}
	if r.continuation || len(r.results) == 0 {
		return v, nil
	}
	if store == nil {
		return Views{}, errors.New("Jev view decisions require a session archive")
	}
	want := make([]archive.JevView, len(r.results))
	for i, x := range r.results {
		want[i].CallID = x.id // explicit FULL unless positively verified below
	}
	if !v.armed {
		_, err := store.CommitJevViews(ctx, session, ttl, want, nil)
		return v, err
	}
	ids := make([]string, len(want))
	for i := range want {
		ids[i] = want[i].CallID
	}
	prior, err := store.JevViews(ctx, session, ids)
	if err != nil {
		_, demoteErr := store.CommitJevViews(ctx, session, ttl, want, nil)
		return Views{}, errors.Join(err, demoteErr)
	}
	verified := make(map[int]archive.Original)
	var candidates []Candidate
	var indexes []int
	hasTask := strings.TrimSpace(r.task) != ""
	for i, x := range r.results {
		old, seen := prior[x.id]
		fresh := !seen && hasTask && x.resultIndex >= r.trailing && x.callIndex > r.lastUser
		if (seen && old.Ref == "") || (!seen && !fresh) || policy.excludes(x.tool) {
			continue
		}
		o, ok := x.original()
		if !ok {
			continue
		}
		if seen {
			proof := x.proof(o)
			if old.CallID == x.id && old.Proof == proof && sameEntry(ctx, store, session, old.Ref, o) {
				want[i] = old
				verified[i] = o
			}
		} else if tokenCount(o.Text) >= policy.MinToolTokens {
			candidates = append(candidates, Candidate{ID: x.id, Tool: x.tool, Input: x.args, Text: o.Text})
			indexes = append(indexes, i)
			verified[i] = o
		}
	}
	var titles map[string]string
	if len(candidates) > 0 {
		accepted := judge(ctx, r.task, candidates)
		var entries []archive.Original
		selected := indexes[:0]
		for j, c := range candidates {
			if accepted[c.ID] {
				i := indexes[j]
				selected = append(selected, i)
				entries = append(entries, verified[i])
			}
		}
		if len(entries) != 0 {
			refs, err := store.PutBatch(ctx, session, entries, ttl)
			confirmed := err == nil && len(refs) == len(entries)
			for j := 0; confirmed && j < len(entries); j++ {
				confirmed = refs[j] != "" && sameEntry(ctx, store, session, refs[j], entries[j])
			}
			if confirmed {
				titles = make(map[string]string, len(selected))
				for j, i := range selected {
					want[i].Proof, want[i].Ref = r.results[i].proof(verified[i]), refs[j]
					x := r.results[i]
					title := preview(x, "", policy.MaxHeadChars)
					if title == "" {
						title = x.tool
					}
					titles[x.id] = title
				}
			}
		}
	}
	actual, err := store.CommitJevViews(ctx, session, ttl, want, titles)
	if err != nil {
		return Views{}, err
	}
	for i, row := range want {
		if row.Ref == "" || actual[row.CallID] != row {
			continue
		}
		if v.byID == nil {
			v.byID = make(map[string]replacement)
		}
		value, _ := json.Marshal(pointer(row.Ref, v.tool, preview(r.results[i], verified[i].Text, policy.MaxHeadChars)))
		v.byID[row.CallID] = replacement{row.Proof, value}
	}
	return v, nil
}

// Render checks each surviving pair again. A projection may have removed
// whole turns or moved item offsets; it is not authority to edit new outputs.
func (v Views) Render(body []byte) ([]byte, error) {
	if len(v.byID) == 0 {
		return body, nil
	}
	r, err := inspect(body, v.tool)
	if err != nil {
		return nil, err
	}
	if !r.native {
		return body, nil
	}
	var out bytes.Buffer
	last := 0
	for _, x := range r.results {
		repl, allowed := v.byID[x.id]
		if !allowed {
			continue
		}
		o, ok := x.original()
		if !ok || x.proof(o) != repl.proof {
			continue
		}
		out.Write(body[last:x.output.at])
		out.Write(repl.value)
		last = x.output.at + len(x.output.data)
	}
	if last == 0 {
		return body, nil
	}
	out.Write(body[last:])
	return out.Bytes(), nil
}
