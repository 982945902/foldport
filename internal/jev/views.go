package jev

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/promptstats"
	"foldport/internal/toolresult"
)

type replacement struct {
	proof string
	ref   string
	value []byte // JSON string containing the recoverable pointer
}

type argumentReplacement struct {
	replacement
	original archive.Original
}

type Views struct {
	armed       bool
	tool        string
	byID        map[string]replacement
	scripts     map[string]argumentReplacement
	repeated    map[string]duplicate
	history     map[string]replacement
	protected   map[string]bool
	ToolSavings map[int]int // planned reductions and reservations for the history scheduler
	store       *archive.Store
	session     string
	ttl         time.Duration
	shake       *ShakeReplay
	shaken      map[string]shakenPointer
}

func (v Views) Armed() bool { return v.armed }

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
		return archive.Original{Kind: "tool", Text: s}, s != "" && restorable(s, x.output.data) && !archive.IncompleteToolOutput(s)
	}
	count, plain := 0, true
	ok := x.output.children('[', func(_ string, v span) {
		if !plain {
			return
		}
		part, unique := v.object()
		s, textual := part["text"].str()
		plain = unique && len(part) == 2 && part.text("type") == "input_text" && textual && restorable(s, part["text"].data) && !archive.IncompleteToolOutput(s)
		count++
	})
	if !ok || !plain || count == 0 {
		return archive.Original{}, false
	}
	// The archive holds the array itself, not a concatenation that loses
	// boundaries, escaping, or the exact JSON that was sent by the host.
	return archive.Original{Kind: "tool_parts", Text: string(x.output.data)}, true
}

// Native text-part arrays can represent annotated or multi-part tool output.
// A single plain text part can be shortened without losing part boundaries.
func plainText(o archive.Original) (string, bool) {
	if o.Kind == "tool" {
		return o.Text, true
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(o.Text), &parts) != nil || len(parts) != 1 {
		return "", false
	}
	return parts[0].Text, true
}

func (x *exchange) qualifiedTool() string {
	if x.callMeta[1] == "" {
		return x.tool
	}
	var namespace string
	if err := json.Unmarshal([]byte(x.callMeta[1]), &namespace); err != nil {
		return ""
	}
	return toolresult.QualifiedName(namespace, x.tool)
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
	return x.payloadProof(o.Kind, payload)
}

func (x *exchange) payloadProof(kind string, payload [32]byte) string {
	meta, _ := json.Marshal([...]any{x.id, x.typ, x.tool, x.callMeta, x.resultMeta, kind,
		sha256.Sum256([]byte(x.args)), payload})
	digest := sha256.Sum256(meta)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// The proof binds the exact original. Persist the selected ranges so replay is
// deterministic and never calls the model again. Unknown view versions go FULL.
const trimProofMarker = ".trim1."
const runnerProof = "runner1"

func runnerExcerpt(name, arguments string, o archive.Original, overhead int) string {
	if !toolresult.IsShell(name) || len(o.Text) <= toolresult.TrimByteThreshold {
		return ""
	}
	text, ok := plainText(o)
	if !ok {
		return ""
	}
	return toolresult.RunnerExcerpt(name, arguments, text, overhead)
}

func trimExcerpt(proof, text string) string {
	_, encoded, ok := strings.Cut(proof, trimProofMarker)
	if !ok || len(encoded) > 2048 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	var keep []toolresult.LineRange
	if err != nil || json.Unmarshal(raw, &keep) != nil {
		return ""
	}
	return toolresult.TrimLines(text, keep)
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
	v := Views{armed: armed && r.ready, tool: policy.ToolName, shake: policy.Shake}
	if v.armed && policy.Feedback != nil {
		*policy.Feedback = r.retrievalFeedback(ctx, store, session)
	}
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
	var scripts []evalScript
	if policy.Trim != nil || policy.TrimScripts {
		for _, x := range r.results {
			if policy.excludes(x.tool) {
				continue
			}
			if script, ok := readEvalScript(x); ok {
				script.row = len(want)
				scripts = append(scripts, script)
				want = append(want, archive.JevView{CallID: evalScriptKey + x.id})
			}
		}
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
	v.store, v.session, v.ttl = store, session, ttl
	v.prepareShake(ctx, r, policy)
	hasTask := strings.TrimSpace(r.task) != ""
	// Content-addressed refs have a fixed width and contain no JSON escapes.
	const sampleRef = "fp_AAAAAAAAAAAAAAAAAAAAAA"
	var newScripts []*evalScript
	var argumentRef func(archive.Original) (string, error)
	// Keep the first provider view stable. A recent result without explicit
	// completion stays full, including after subsequent user turns.
	for i := range scripts {
		script := &scripts[i]
		x := script.call
		old, seen := prior[want[script.row].CallID]
		_, resultSeen := prior[x.id]
		fresh := !resultSeen && hasTask && x.resultIndex >= r.trailing && x.callIndex > r.lastUser
		if !script.legacy {
			fresh = !resultSeen && hasTask && (x.resultIndex < r.lastUser || (fresh && x.allowsArgumentView(r.lastUser)))
		}
		if (seen && old.Ref == "") || (!seen && !fresh) {
			continue
		}
		if seen {
			if !script.matchesProof(old.Proof) {
				continue
			}
			if argumentRef == nil {
				argumentRef = archive.OriginalRefs(ctx, session)
			}
			original := script.original()
			ref, err := argumentRef(original)
			if err != nil || old.Ref != ref || !sameEntry(ctx, store, session, ref, original) {
				continue
			}
			want[script.row] = old
			script.value = script.replacement(old.Ref, v.tool)
		} else {
			before := len(x.arguments.data)
			if before-len(script.replacement(sampleRef, v.tool)) < max(256, before/10) {
				continue
			}
			newScripts = append(newScripts, script)
		}
	}
	verified := make(map[int]archive.Original)
	var candidates []Candidate
	var indexes []int
	var selected []int
	var trimInputs []toolresult.TrimInput
	var trimIndexes []int
	type viewExcerpt struct{ proof, text string }
	var excerpts map[int]viewExcerpt
	keepExcerpt := func(i int, proof, text string) {
		if excerpts == nil {
			excerpts = make(map[int]viewExcerpt)
		}
		excerpts[i] = viewExcerpt{proof, text}
	}
	trimOverhead := len(archive.ToolExcerpt(sampleRef, v.tool, ""))
	for i, x := range r.results {
		old, seen := prior[x.id]
		if replay, ok := v.shaken[x.id]; ok {
			proof, _, _ := strings.Cut(old.Proof, ".")
			if old.Ref == replay.ref && proof == replay.proof {
				want[i] = old
			}
			continue
		}
		fresh := !seen && hasTask && x.resultIndex >= r.trailing && x.callIndex > r.lastUser
		if (seen && old.Ref == "") || (!seen && !fresh) || policy.excludes(x.tool) {
			continue
		}
		name := x.qualifiedTool()
		if toolresult.IsRecovery(name) {
			continue
		}
		o, ok := x.original()
		if !ok {
			continue
		}
		if seen {
			proof, mode, shortened := strings.Cut(old.Proof, ".")
			if proof != x.proof(o) || !sameEntry(ctx, store, session, old.Ref, o) {
				continue
			}
			if shortened {
				text, ok := plainText(o)
				if !ok {
					continue
				}
				var excerpt string
				if mode == browserRunProof && isBrowserRun(name, x.args) {
					excerpt = browserRunExcerpt(text, trimOverhead)
				} else if mode == runnerProof {
					excerpt = toolresult.RunnerExcerpt(name, x.args, text, trimOverhead)
				} else if policy.Trim != nil {
					excerpt = trimExcerpt(old.Proof, text)
				}
				if excerpt == "" {
					continue
				}
				keepExcerpt(i, "", excerpt)
			}
			want[i] = old
		} else if isGitFileRead(name, x.args) {
			continue
		} else if isBrowserRun(name, x.args) {
			text, ok := plainText(o)
			if !ok {
				continue
			}
			excerpt := browserRunExcerpt(text, trimOverhead)
			if excerpt == "" {
				continue
			}
			keepExcerpt(i, "."+browserRunProof, excerpt)
			selected = append(selected, i)
		} else if excerpt := runnerExcerpt(name, x.args, o, trimOverhead); excerpt != "" {
			keepExcerpt(i, "."+runnerProof, excerpt)
			selected = append(selected, i)
		} else if policy.Trim != nil {
			text, ok := plainText(o)
			if !ok || len(text) <= toolresult.TrimByteThreshold {
				continue
			}
			trimInputs = append(trimInputs, toolresult.TrimInput{Tool: name, Arguments: x.args, Text: text})
			trimIndexes = append(trimIndexes, i)
		} else if policy.Judge.ID != "" {
			if tokenCount(o.Text) < policy.MinToolTokens {
				continue
			}
			candidates = append(candidates, Candidate{ID: x.id, Tool: x.tool, Input: x.args, Text: o.Text})
			indexes = append(indexes, i)
		}
		verified[i] = o
	}
	if len(candidates) > 0 {
		accepted := judge(ctx, policy.Judge, r.task, candidates)
		for j, c := range candidates {
			if accepted[c.ID] {
				i := indexes[j]
				selected = append(selected, i)
			}
		}
	}
	if len(trimInputs) != 0 {
		keep := policy.Trim(ctx, r.task, trimInputs)
		if len(keep) != 0 {
			for j, input := range trimInputs {
				ranges := toolresult.ProtectDiagnostics(input.Text, keep[j])
				if len(ranges) == 0 {
					continue
				}
				excerpt := toolresult.TrimLines(input.Text, ranges)
				saved := len(input.Text) - len(excerpt) - trimOverhead
				if excerpt == "" || saved < 256 || saved < len(input.Text)/10 {
					continue
				}
				raw, _ := json.Marshal(ranges)
				i := trimIndexes[j]
				keepExcerpt(i, trimProofMarker+base64.RawURLEncoding.EncodeToString(raw), excerpt)
				selected = append(selected, i)
			}
		}
	}
	var titles map[string]string
	if len(selected)+len(newScripts) > 0 {
		entries := make([]archive.Original, 0, len(selected)+len(newScripts))
		for _, i := range selected {
			entries = append(entries, verified[i])
		}
		for _, script := range newScripts {
			entries = append(entries, script.original())
		}
		refs, err := store.PutBatch(ctx, session, entries, ttl)
		if err == nil && len(refs) == len(entries) {
			titles = make(map[string]string, len(entries))
			for j, i := range selected {
				if refs[j] == "" || !sameEntry(ctx, store, session, refs[j], entries[j]) {
					continue
				}
				want[i].Proof = r.results[i].proof(verified[i]) + excerpts[i].proof
				want[i].Ref = refs[j]
				x := r.results[i]
				title := preview(x, "", policy.MaxHeadChars)
				if title == "" {
					title = x.tool
				}
				titles[x.id] = title
			}
			for j, script := range newScripts {
				entry := len(selected) + j
				ref := refs[entry]
				if ref == "" || !sameEntry(ctx, store, session, ref, entries[entry]) {
					continue
				}
				script.value = script.replacement(ref, v.tool)
				row := &want[script.row]
				row.Proof = script.proof()
				row.Ref = ref
				titles[row.CallID] = script.call.tool
				if script.legacy {
					titles[row.CallID] += ": " + head(script.source, policy.MaxHeadChars)
				}
			}
		}
	}
	actual, err := store.CommitJevViews(ctx, session, ttl, want, titles)
	if err != nil {
		return Views{}, err
	}
	for i, row := range want[:len(r.results)] {
		if row.Ref == "" || actual[row.CallID] != row {
			continue
		}
		if v.byID == nil {
			v.byID = make(map[string]replacement)
		}
		var text string
		if excerpt := excerpts[i].text; excerpt != "" {
			text = archive.ToolExcerpt(row.Ref, v.tool, excerpt)
		} else {
			text = pointer(row.Ref, v.tool, preview(r.results[i], verified[i].Text, policy.MaxHeadChars))
		}
		value, _ := json.Marshal(text)
		wireProof, _, _ := strings.Cut(row.Proof, ".")
		v.byID[row.CallID] = replacement{proof: wireProof, ref: row.Ref, value: value}
	}
	for _, script := range scripts {
		row := want[script.row]
		if row.Ref == "" || actual[row.CallID] != row || (!script.legacy && !script.call.allowsArgumentView(r.lastUser)) {
			continue
		}
		if v.scripts == nil {
			v.scripts = make(map[string]argumentReplacement)
		}
		v.scripts[script.call.id] = argumentReplacement{
			replacement: replacement{proof: row.Proof, ref: row.Ref, value: script.value},
			original:    script.original(),
		}
	}
	if err := v.prepareMemory(ctx, r, policy); err != nil {
		return Views{}, err
	}
	v.repeated = v.duplicates(r, policy)
	if err := v.prepareHistory(ctx, r, policy); err != nil {
		return Views{}, err
	}
	if n := len(v.byID) + len(v.scripts) + len(v.repeated) + len(v.history) + len(v.protected) + len(v.shaken); n != 0 {
		v.ToolSavings = make(map[int]int, n)
		for id := range v.shaken {
			v.ToolSavings[r.byID[id].resultIndex] = 0
		}
		for id := range v.protected {
			v.ToolSavings[r.byID[id].resultIndex] = 0
		}
		for id, output := range v.byID {
			x := r.byID[id]
			v.ToolSavings[x.resultIndex] = max(0, (promptstats.Weight(x.output.data)-promptstats.Weight(output.value))/4)
		}
		for id, script := range v.scripts {
			x := r.byID[id]
			v.ToolSavings[x.callIndex] = max(0, (promptstats.Weight(x.arguments.data)-promptstats.Weight(script.value))/4)
		}
		// Duplicate pointers depend on a later full witness surviving render.
		// Reserve both sides without claiming conditional savings in advance.
		for id, d := range v.repeated {
			v.ToolSavings[r.byID[id].resultIndex] = 0
			v.ToolSavings[r.byID[d.group.newer].resultIndex] = 0
		}
		for id, receipt := range v.history {
			x := r.byID[id]
			v.ToolSavings[x.resultIndex] = (promptstats.Weight(x.output.data) - promptstats.Weight(receipt.value)) / 4
		}
	}
	return v, nil
}

// Render checks each surviving pair again. A projection may have removed
// whole turns or moved item offsets; it is not authority to edit new outputs.
func (v Views) Render(ctx context.Context, body []byte) ([]byte, int, error) {
	if v.shake != nil {
		clear(v.shake.pointers)
	}
	if len(v.byID)+len(v.scripts)+len(v.repeated)+len(v.history)+len(v.shaken) == 0 {
		return body, 0, nil
	}
	r, err := inspect(body, v.tool)
	if err != nil {
		return nil, 0, err
	}
	if !r.native {
		return body, 0, nil
	}
	repeated, err := v.renderDuplicates(ctx, r)
	if err != nil {
		return nil, 0, err
	}
	type wireEdit struct {
		original span
		value    []byte
	}
	var batch [8]wireEdit
	edits := batch[:0]
	var refs []string
	var argumentTargets map[string]bool
	trace := promptstats.From(ctx)
	historyEnd := 0
	if len(v.history) > 0 && r.ready && strings.TrimSpace(r.task) != "" {
		historyEnd = v.historyEnd(r)
	}
	for i, x := range r.results {
		output, script := v.byID[x.id], v.scripts[x.id]
		if output.value == nil {
			output = repeated[x.id]
		}
		if i < historyEnd && v.history[x.id].value != nil {
			output = v.history[x.id]
		}
		if script.value != nil && (!strings.HasSuffix(script.proof, argumentProofVersion) || x.allowsArgumentView(r.lastUser)) && x.matchesEvalProof(script.proof) {
			// A prepared view can outlive its original. Share the live check
			// when multiple calls reference the same content-addressed source.
			live, checked := argumentTargets[script.ref]
			if !checked {
				live = sameEntry(ctx, v.store, v.session, script.ref, script.original)
				if argumentTargets == nil {
					argumentTargets = make(map[string]bool)
				}
				argumentTargets[script.ref] = live
			}
			if live {
				edits = append(edits, wireEdit{x.arguments, script.value})
				refs = append(refs, script.ref)
				if trace != nil {
					proof, _, _ := strings.Cut(script.proof, ".")
					trace.RecordPointer(x.id, "arguments", proof, x.arguments.data, script.value)
				}
			}
		}
		if replay, ok := v.shaken[x.id]; ok && x.matchesShaken(replay) {
			edits = append(edits, wireEdit{x.output, replay.value})
			refs = append(refs, replay.ref)
			v.shake.remember(x.id, replay.forwardedPointer)
			if trace != nil {
				trace.RecordPointer(x.id, "output", replay.proof, x.output.data, replay.value)
			}
			continue
		}
		if output.value == nil {
			continue
		}
		o, ok := x.original()
		if !ok {
			continue
		}
		proof := x.proof(o)
		if output.proof == proof {
			edits = append(edits, wireEdit{x.output, output.value})
			refs = append(refs, output.ref)
			if v.shake != nil && o.Kind == "tool" && x.typ == "function_call" {
				v.shake.remember(x.id, forwardedPointer{output, sha256.Sum256([]byte(o.Text))})
			}
			if trace != nil {
				trace.RecordPointer(x.id, "output", proof, x.output.data, output.value)
			}
		}
	}
	if len(edits) == 0 {
		return body, 0, nil
	}
	if len(v.scripts) != 0 {
		slices.SortFunc(edits, func(a, b wireEdit) int { return a.original.at - b.original.at })
	}
	var out bytes.Buffer
	last := 0
	for _, edit := range edits {
		out.Write(body[last:edit.original.at])
		out.Write(edit.value)
		last = edit.original.at + len(edit.original.data)
	}
	out.Write(body[last:])
	v.store.RememberArchiveRefs(ctx, v.session, refs)
	return out.Bytes(), len(edits), nil
}
