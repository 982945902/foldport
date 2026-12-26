package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
	"foldport/internal/textunit"
	"foldport/internal/toolresult"
)

type declaration struct {
	Type         string        `json:"type"`
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	DeferLoading bool          `json:"defer_loading"`
	Tools        []declaration `json:"tools"`
}

// Prefer the structured tool when this request declares it. A forced legacy
// tool or a client that only declares the legacy tool still gets hashed refs.
func compressionTool(body []byte) (name string, structured bool) {
	var r struct {
		Tools             []declaration   `json:"tools"`
		ToolChoice        json.RawMessage `json:"tool_choice"`
		ContextManagement json.RawMessage `json:"context_management"`
	}
	if json.Unmarshal(body, &r) != nil || (len(r.ContextManagement) != 0 && string(r.ContextManagement) != "null") {
		return "", false
	}
	var forced string
	switch string(r.ToolChoice) {
	case "", "null", `"auto"`, `"required"`:
	default:
		var choice struct{ Type, Name, Namespace string }
		if json.Unmarshal(r.ToolChoice, &choice) != nil || choice.Type != "function" || choice.Name == "" {
			return "", false
		}
		forced = choice.Name
		if choice.Namespace != "" {
			forced = choice.Namespace + "." + forced
		}
	}
	var modern, preferred, alias string
	var visit func([]declaration, string)
	visit = func(tools []declaration, prefix string) {
		for _, t := range tools {
			if t.DeferLoading {
				continue
			}
			if t.Type == "namespace" && t.Name != "" {
				visit(t.Tools, prefix+t.Name+".")
				continue
			}
			name := prefix + t.Name
			if t.Type != "function" || (forced != "" && name != forced) {
				continue
			}
			if toolresult.IsSummarySubmission(t.Name) && strings.Contains(strings.ToLower(t.Description), "foldport") {
				modern = name
				continue
			}
			if t.Name == "foldport_compress" || toolresult.IsCompression(t.Name) && strings.Contains(strings.ToLower(t.Description), "foldport") {
				if t.Name == "compress" {
					alias = name
				} else {
					preferred = name
				}
			}
		}
	}
	visit(r.Tools, "")
	if modern != "" {
		return modern, true
	}
	if preferred != "" {
		return preferred, false
	}
	return alias, false
}

// Signed reasoning, users, media, and unknown items stay on the wire. An
// assistant message or a whole group of interleaved calls/results on either
// side is independently eligible, even in a single long-running user turn.
func safeGroups(items []item, p Policy) []block {
	firstUser := -1
	callCounts := make(map[string]int)
	for i, it := range items {
		if firstUser < 0 {
			if it.user {
				firstUser = i
			} else if it.kind != "instruction" && it.kind != "summary" {
				return nil // delta without a known user turn
			}
		}
		if it.callID != "" {
			callCounts[it.callID]++
		}
	}
	if firstUser < 0 || len(items)-p.KeepRecent <= firstUser+1 {
		return nil
	}
	var groups []block
	pending := make(map[string]bool)
	first := firstUser + 1
	for i := first; i < len(items)-p.KeepRecent; i++ {
		it := items[i]
		switch {
		case it.kind == "assistant":
		case it.kind == "call" && callCounts[it.callID] == 2 && !pending[it.callID]:
			pending[it.callID] = true
		case it.kind == "result" && pending[it.callID]:
			delete(pending, it.callID)
		default:
			clear(pending)
			first = i + 1
			continue
		}
		if len(pending) == 0 {
			groups = append(groups, block{first: first, past: i + 1})
			first = i + 1
		}
	}
	if !p.QuietReceipts {
		eligible, total := groups[:0], 0
		for lo := 0; lo < len(groups); {
			hi := lo + 1
			for hi < len(groups) && groups[hi-1].past == groups[hi].first {
				hi++
			}
			size := items[groups[hi-1].past-1].end - items[groups[lo].first].start
			if size > minAuthoredBytes {
				total += size
				eligible = append(eligible, groups[lo:hi]...)
			}
			lo = hi
		}
		if total < p.BlockBytes {
			return nil
		}
		return eligible
	}
	return groups
}

func quietResultBatch(items []item) bool {
	if len(items) == 0 || !items[len(items)-1].resultItem {
		return false
	}
	// Walk back through the issuing calls. Parallel returns may arrive out of
	// order with another result or an opaque item between them.
	first := len(items) - 1
	for i := first; i >= first; i-- {
		it := items[i]
		if !it.paired || it.disposition == toolresult.Data {
			return false
		}
		if it.resultItem {
			first = min(first, it.callIndex)
		}
	}
	return true
}

func leadingInstructions(items []item) int {
	base := 0
	for base < len(items) && items[base].kind == "instruction" {
		base++
	}
	return base
}

// Only a native, request-bound note may be omitted. All other items, including
// user copies of the note, retain their original bytes in the rolling digest.
func (p Policy) anchorLayout(body []byte, items []item) (int, []int) {
	base := leadingInstructions(items)
	if p.BranchNote == "" || len(p.BranchNote) > 640 {
		return base, nil
	}
	var skip []int
	for _, proof := range strings.Split(p.BranchNote, ",") {
		i := verifiedNote(proof, body, items, base)
		if i < 0 || len(skip) >= 8 || len(skip) > 0 && i <= skip[len(skip)-1] {
			return base, nil
		}
		skip = append(skip, i)
	}
	for len(skip) != 0 && skip[0] == base {
		base += 1 + leadingInstructions(items[base+1:])
		skip = skip[1:]
	}
	return base, skip
}

func verifiedNote(proof string, body []byte, items []item, base int) int {
	index, digest, ok := strings.Cut(proof, ":")
	if !ok || len(digest) != sha256.Size*2 {
		return -1
	}
	i, err := strconv.Atoi(index)
	if err != nil || i < base || i >= len(items) || !items[i].user {
		return -1
	}
	raw := body[items[i].start:items[i].end]
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest {
		return -1
	}
	var note struct{ Content []struct{ Type, Text string } }
	if json.Unmarshal(raw, &note) != nil || len(note.Content) != 1 || note.Content[0].Type != "input_text" ||
		!strings.HasPrefix(note.Content[0].Text, ompwire.BranchNotesHeader) {
		return -1
	}
	return i
}

func foldAnchors(ctx context.Context, session string, body []byte, items []item, base int, skips []int) func(int) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s:", len(session), session)
	last := 0
	if base < len(items) {
		last = items[base].start
	}
	var digest [sha256.Size]byte
	return func(past int) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if past <= base || past > len(items) {
			return "", nil
		}
		end := items[past-1].end
		position := past - base
		for _, skip := range skips {
			if past <= skip {
				break
			}
			position--
			if last < items[skip].end {
				// Omit the note and its preceding comma, keeping the next separator.
				h.Write(body[last:items[skip-1].end])
				last = items[skip].end
			}
		}
		if end > last {
			h.Write(body[last:end])
			last = end
		}
		return fmt.Sprintf("m%05d_%s", position, hex.EncodeToString(h.Sum(digest[:0])[:12])), nil
	}
}

func grantProof(ctx context.Context, session string, body []byte, items []item, p Policy) archive.FoldOfferProof {
	var anchor func(int) (string, error)
	var base, limit int
	var skip []int
	initialized := false
	return func(past int) (string, error) {
		if !initialized {
			initialized = true
			if items == nil {
				start, end, err := inputRange(body)
				if err != nil {
					return "", err
				}
				if end != 0 {
					items, err = readItems(ctx, body, start, end, 0, p.QuietReceipts)
					if err != nil {
						return "", err
					}
				}
			}
			base, skip = p.anchorLayout(body, items)
			limit = len(items) - p.KeepRecent
			if limit > base {
				anchor = foldAnchors(ctx, session, body, items, base, skip)
			}
		}
		// Grant IDs use history positions. Eligibility and rendering use wire positions.
		if past <= 0 || past > limit-base {
			return "", nil
		}
		past += base
		for _, i := range skip {
			if past <= i {
				break
			}
			past++
		}
		if past > limit {
			return "", nil
		}
		return anchor(past)
	}
}

func foldOffers(ctx context.Context, session string, body []byte, items []item, groups []block, p Policy) ([]archive.FoldOffer, error) {
	if len(groups) == 0 {
		return nil, ctx.Err()
	}
	base, skip := p.anchorLayout(body, items)
	anchor := foldAnchors(ctx, session, body, items, base, skip)
	offers := make([]archive.FoldOffer, len(groups))
	for i, g := range groups {
		start, err := anchor(g.first + 1)
		if err != nil {
			return nil, err
		}
		end := start
		if g.past != g.first+1 {
			end, err = anchor(g.past)
			if err != nil {
				return nil, err
			}
		}
		offers[i] = archive.FoldOffer{
			First: g.first, Past: g.past, StartRef: start, EndRef: end,
			Separator: body[items[g.first-1].end:items[g.first].start],
			Body:      body[items[g.first].start:items[g.past-1].end],
		}
		if !p.QuietReceipts {
			continue
		}
		// Recovery pairs remain literal even in a parallel group. Ordinary
		// status receipts carry no weight alongside substantive results.
		for _, it := range items[g.first:g.past] {
			if it.disposition == toolresult.Recovery {
				offers[i].Weight = 0
				break
			}
			if it.disposition == toolresult.Data {
				offers[i].Weight += it.end - it.start
			}
		}
	}
	if !p.QuietReceipts {
		return offers, nil
	}
	// Adjacent small groups can be combined into a single smaller summary.
	// Keep every endpoint for placement of summaries committed by older versions.
	for lo := 0; lo < len(offers); {
		hi := lo + 1
		if offers[lo].Weight > 0 {
			for hi < len(offers) && offers[hi].Weight > 0 && offers[hi-1].Past == offers[hi].First {
				hi++
			}
			if items[offers[hi-1].Past-1].end-items[offers[lo].First].start <= minAuthoredBytes {
				for i := lo; i < hi; i++ {
					offers[i].Weight = 0
				}
			}
		}
		lo = hi
	}
	return offers, nil
}

func projectAuthored(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, p Policy, offered *bool) ([]byte, error) {
	if p.TokenTrigger && p.window > 0 && p.nudges != nil && store != nil {
		out, _, err := projectModelTurn(ctx, store, session, ttl, body, p, nil, offered)
		return out, err
	}
	large := len(body) >= p.TriggerBytes
	if p.QuietReceipts && !large {
		if store == nil {
			return body, nil
		}
		active, err := store.HasFoldHistory(ctx, session)
		if err != nil {
			return nil, err
		}
		if !active {
			return body, store.CheckFoldOfferBranch(ctx, session, grantProof(ctx, session, body, nil, p))
		}
	}
	var err error
	var start, end int
	if large || p.QuietReceipts {
		start, end, err = inputRange(body)
		if err != nil {
			return nil, err
		}
	}
	var items []item
	var groups []archive.FoldOffer
	var tool string
	var structured bool
	if end != 0 && large && !p.QuietReceipts {
		tool, structured = compressionTool(body)
	}
	if end != 0 && (tool != "" || p.QuietReceipts) {
		items, err = readItems(ctx, body, start, end, 0, p.QuietReceipts)
		if err != nil {
			return nil, err
		}
		groups, err = foldOffers(ctx, session, body, items, safeGroups(items, p), p)
		if err != nil {
			return nil, err
		}
		if p.QuietReceipts && large && len(groups) != 0 && !quietResultBatch(items) {
			tool, structured = compressionTool(body)
		}
	}
	if store == nil {
		total := 0
		for _, group := range groups {
			total += group.Weight
		}
		if tool != "" && (total >= p.BlockBytes || !p.QuietReceipts && len(groups) != 0) {
			return nil, errors.New("history projection requires an archive")
		}
		return body, nil
	}
	gate := 0
	if p.QuietReceipts {
		gate = p.BlockBytes
	}
	views, offers, err := syncAuthoredOffers(ctx, store, session, ttl, groups, tool != "", gate, structured, grantProof(ctx, session, body, items, p), p)
	if err != nil {
		return nil, err
	}
	views, _, err = applySubmittedFolds(ctx, store, session, body, items, views, p, time.Now(), false)
	if err != nil {
		return nil, err
	}
	return renderAuthored(ctx, body, items, views, offers, tool, p, structured, offered, offerNoticeReplay{})
}

var summaryEnvelopeBytes = len(authoredMessage(exampleRef, "", ""))

func syncAuthoredOffers(ctx context.Context, store *archive.Store, session string, ttl time.Duration, groups []archive.FoldOffer, advertise bool, gate int, structured bool, proof archive.FoldOfferProof, p Policy) ([]archive.FoldView, []archive.FoldOffer, error) {
	if structured {
		// Even an unescaped ASCII summary at the minimum must save at least one byte.
		minimum := summaryEnvelopeBytes + p.MinSummaryChars + 1
		return store.SyncFoldOfferIDs(ctx, session, ttl, groups, advertise, gate, minimum, proof, p.offerTrace)
	}
	if err := store.CheckFoldOfferBranch(ctx, session, proof); err != nil {
		return nil, nil, err
	}
	return store.SyncFoldOffers(ctx, session, ttl, groups, advertise, gate)
}

func renderAuthored(ctx context.Context, body []byte, items []item, views []archive.FoldView, offers []archive.FoldOffer, tool string, p Policy, structured bool, offered *bool, replay offerNoticeReplay) ([]byte, error) {
	if len(offers) == 0 && len(views) == 0 && len(replay.notices) == 0 {
		return body, nil
	}
	var out bytes.Buffer
	var hint strings.Builder
	trace := promptstats.From(ctx)
	j, last, removed := 0, 0, 0
	edits := summaryReplayEdits(body, items, views, p.layer)
	notices := replay.notices
	writeThrough := func(end int) {
		for {
			if len(notices) > 0 && notices[0].offset <= end && (len(edits) == 0 || notices[0].offset <= edits[0].start) {
				at := notices[0].offset
				out.Write(body[last:at])
				out.WriteByte(',')
				out.Write(notices[0].Message)
				last = at
				notices = notices[1:]
			} else if len(edits) > 0 && edits[0].end <= end {
				edit := edits[0]
				out.Write(body[last:edit.start])
				out.Write(edit.arguments)
				last = edit.end
				edits = edits[1:]
			} else {
				break
			}
		}
		out.Write(body[last:end])
		last = end
	}
	for i := 0; i < len(offers) || j < len(views); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if j < len(views) && (i == len(offers) || views[j].First < offers[i].First) {
			v := views[j]
			lo, hi := items[v.First].start, items[v.Past-1].end
			writeThrough(lo)
			msg := p.layer.Message(v)
			out.Write(msg)
			measureHistory(trace, body, items[v.First:v.Past], msg)
			last = hi
			removed += v.Past - v.First - 1
			j++
			continue
		}
		o := offers[i]
		if hint.Len() == 0 {
			if structured {
				fmt.Fprintf(&hint, "Use %s to summarize consumed history. Submit {\"summaries\":[{\"offer_id\":\"<offered ID>\",\"topic\":\"short title\",\"summary\":\"…\"}]}. Submit up to %d IDs from this list, with %d–%d UTF-16 units per summary. Include a concise topic (a few words) for each item; omit topic only when the byte budget is too tight. Each byte budget covers JSON-escaped summary and topic together (including the topic newline). Preserve decisions, evidence, and outstanding work. Item numbers locate the source.\n", tool, archive.MaxFoldOfferBatch, p.MinSummaryChars, p.MaxSummaryChars)
				if replay.anchor != nil {
					hint.WriteString("Use this list only when it is the last input item. Retry an older ID only as instructed by the tool.\n")
				}
			} else {
				fmt.Fprintf(&hint, "Use %s for consumed history. Copy the full start and end refs from the same offered line, including their hash suffixes. Submit one batched content string with a '<start-ref>–<end-ref> optional topic' header and a newline before each summary. Each line is a separate contiguous range; submit separate summaries for separate lines. Item numbers are only for locating the source. Preserve decisions, evidence, and outstanding work. Write at least %d UTF-16 units of summary across the batch and at most %d per summary.\n", tool, p.MinSummaryChars, p.MaxSummaryChars)
			}
			if guide := p.memoryGuide(); guide != "" {
				hint.WriteString(strings.TrimSpace(guide))
				hint.WriteByte('\n')
			}
		}
		i++
		if structured {
			if p.settled(o.First, o.Past) {
				fmt.Fprintf(&hint, "Prioritize the reviewed evidence in items %d–%d. Keep decisive values and caveats.\n", o.First+1-removed, o.Past-removed)
			}
			fmt.Fprintf(&hint, "%s (items %d–%d, budget %d bytes)\n", o.ID, o.First+1-removed, o.Past-removed, o.SourceBytes-summaryEnvelopeBytes-1)
			continue
		}
		for i < len(offers) && o.Past == offers[i].First {
			o.Past, o.EndRef = offers[i].Past, offers[i].EndRef
			i++
		}
		fmt.Fprintf(&hint, "%s–%s (items %d–%d)\n", o.StartRef, o.EndRef, o.First+1-removed, o.Past-removed)
	}
	if hint.Len() != 0 {
		// Append a developer instruction after the last complete input value:
		// historical message bytes and the adjacency of tool pairs stay intact.
		at := items[len(items)-1].end
		writeThrough(at)
		msg, _ := json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{"developer", hint.String()})
		sent := true
		if structured && replay.anchor != nil {
			var previous offerNotice
			if n := len(replay.notices); n > 0 {
				previous = replay.notices[n-1]
			}
			if previous.offset == at && bytes.Equal(previous.Message, msg) {
				msg = nil
			} else {
				var err error
				sent, err = replay.remember(ctx, len(items), msg, offers)
				if err != nil {
					return nil, err
				}
				if !sent {
					msg = nil
				}
			}
		}
		if msg != nil {
			out.WriteByte(',')
			out.Write(msg)
		}
		if sent && structured && offered != nil {
			*offered = true
		}
	}
	writeThrough(len(body))
	return out.Bytes(), nil
}

func measureHistory(trace *promptstats.Trace, body []byte, items []item, summary []byte) {
	if trace == nil {
		return
	}
	var before int
	for _, item := range items {
		before += promptstats.Weight(body[item.start:item.end])
	}
	trace.RecordHistory(before, summary)
}

func authoredMessage(ref, topic, summary string) []byte {
	text := header + ref + "]\n"
	if topic != "" {
		text += topic + "\n"
	}
	msg, _ := json.Marshal(struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{"assistant", text + summary})
	return msg
}

const exampleRef = "fp_AAAAAAAAAAAAAAAAAAAAAA"

var minAuthoredBytes = len(authoredMessage(exampleRef, "", "x"))

const authoredRef = `m[0-9]{5,}_[0-9a-f]{24}`

var rangeHeader = regexp.MustCompile(`^(` + authoredRef + `)[\t ]*[–—-][\t ]*(` + authoredRef + `)(?:[\t ]+(.+))?$`)
var looksLikeRange = regexp.MustCompile(`^m[0-9]+(?:_[[:alnum:]]+)?[\t ]*[–—-]`)

// Compress accepts the model's single batched content argument. Validate the
// entire text before acquiring the writer, including the encoded wire cost of
// each replacement. A native archive ref always has the same 25-byte width.
func Compress(ctx context.Context, store *archive.Store, session string, ttl time.Duration, policy Policy, content string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if policy.Author != "model" || store == nil {
		return nil, errors.New("authored compression requires a model-authored history archive")
	}
	var batch []archive.FoldSubmission
	var lines strings.Builder
	total := 0
	finish := func() error {
		if len(batch) == 0 {
			return nil
		}
		f := &batch[len(batch)-1]
		f.Summary = strings.TrimSpace(lines.String())
		n := textunit.Len(f.Summary)
		if n == 0 || n > policy.MaxSummaryChars {
			return fmt.Errorf("each summary must contain 1–%d UTF-16 units", policy.MaxSummaryChars)
		}
		total += n
		f.MessageBytes = len(authoredMessage("fp_AAAAAAAAAAAAAAAAAAAAAA", f.Topic, f.Summary))
		f.DeferApply = policy.BatchApplySubmitted
		lines.Reset()
		return nil
	}
	lineNumber := 0
	for rest := strings.TrimSpace(content); rest != ""; {
		lineNumber++
		line, tail, _ := strings.Cut(rest, "\n")
		rest = tail
		h := strings.TrimSpace(line)
		if m := rangeHeader.FindStringSubmatch(h); m != nil {
			if err := finish(); err != nil {
				return nil, err
			}
			batch = append(batch, archive.FoldSubmission{StartRef: m[1], EndRef: m[2], Topic: strings.TrimSpace(m[3])})
		} else if len(batch) == 0 || looksLikeRange.MatchString(h) {
			return nil, fmt.Errorf("copy both full hashed refs (mNNNNN_<hash>) from a current Foldport history offer, then start the summary on the next line; invalid range header on line %d. If there is no current offer, continue without calling compress", lineNumber)
		} else {
			lines.WriteString(line)
			lines.WriteByte('\n')
		}
	}
	if err := finish(); err != nil {
		return nil, err
	}
	if total < policy.MinSummaryChars {
		return nil, fmt.Errorf("the submitted summaries need at least %d UTF-16 units in total", policy.MinSummaryChars)
	}
	if policy.SummaryGapAudit {
		policy = policy.WithSummaryAuditBatch()
		for i := range batch {
			f := &batch[i]
			source := store.HistoryRangeAuditSource(ctx, session, f.StartRef, f.EndRef, maxGapSourceBytes)
			policy.auditSubmission(ctx, source, f)
		}
	}
	return store.CommitHistoryFolds(ctx, session, ttl, batch)
}
