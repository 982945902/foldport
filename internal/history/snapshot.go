package history

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
)

// BranchSnapshot belongs to one profile generation. The path comes only from
// local configuration. Never take a filename or replacement from a prompt.
type BranchSnapshot struct {
	Journal    string
	retryAfter time.Time

	mu         sync.Mutex
	file       os.FileInfo
	session    string
	offset     int64
	entries    map[string]journalNode
	branch     ompwire.Branch
	placements map[string]snapshotSpan
	reasoning  map[int]reasoningSpan // one strict placement per visible end in this compact epoch
	frames     *compactFrames
}

type journalNode struct {
	parent   string
	boundary bool
	call     string
	source   [32]byte
	ops      []shakeOp
}

type shakeOp struct {
	Kind, Level, EntryID, ToolCallID, Replacement string
}

type snapshotSpan struct {
	start, end, ref string
	length, offset  int
	shake           [32]byte
	prefix, content [32]byte
}

type reasoningSpan struct {
	snapshotSpan
	model [32]byte
}

func (p Policy) WithBranchSnapshot(s *BranchSnapshot, branch ompwire.Branch) Policy {
	p.snapshot, p.branch = s, branch
	return p
}

// Only discover native top-level journals under configured project folders.
// A missing, duplicated or symlinked filename cannot establish ownership.
func sessionJournal(dir, session string) string {
	if !ompwire.ValidEntryID(session) {
		return ""
	}
	projects, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var path string
	suffix := "_" + session + ".jsonl"
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		dirname := filepath.Join(dir, project.Name())
		files, err := os.ReadDir(dirname)
		if err != nil {
			return ""
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), suffix) {
				continue
			}
			if path != "" || !f.Type().IsRegular() {
				return ""
			}
			path = filepath.Join(dirname, f.Name())
		}
	}
	return path
}

// Only index the current compact epoch. Read appended records once, including
// custom entries between a tool result and the tip. Never cache tool text.
func (s *BranchSnapshot) Open() error {
	f, err := os.Open(s.Journal)
	if err != nil {
		return err
	}
	defer f.Close()
	s.offset, s.session, s.placements, s.branch = 0, "", nil, ompwire.Branch{}
	s.reasoning, s.frames = nil, nil
	s.file, err = f.Stat()
	if err != nil {
		return err
	}
	if !s.file.Mode().IsRegular() {
		return errors.New("omp_snapshot requires a regular journal")
	}
	r := bufio.NewReader(f)
	for i := 0; i < 2; i++ {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return err
		}
		s.offset += int64(len(line))
		var header struct{ Type, ID string }
		if err := json.Unmarshal(line, &header); err != nil {
			return err
		}
		if header.Type == "session" && header.ID != "" {
			s.session = header.ID
			break
		}
		if header.Type != "title" {
			break
		}
	}
	if s.session == "" {
		return errors.New("missing OMP session header")
	}
	// Find the last native boundary without decoding cold epochs.
	buf := make([]byte, 256<<10)
	for end := s.file.Size(); end > s.offset; {
		start := max(s.offset, end-int64(len(buf)))
		chunk := buf[:end-start]
		if _, err := f.ReadAt(chunk, start); err != nil {
			return err
		}
		i := max(bytes.LastIndex(chunk, []byte("\n{\"type\":\"compaction\"")), bytes.LastIndex(chunk, []byte("\n{\"type\":\"reset_boundary\"")))
		if i >= 0 {
			s.offset = start + int64(i) + 1
			break
		}
		if start == s.offset {
			break
		}
		end = start + 32
	}
	s.entries = make(map[string]journalNode)
	return s.read(f)
}

func (s *BranchSnapshot) read(f *os.File) error {
	if _, err := f.Seek(s.offset, 0); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			first := bytes.Clone(line)
			line, err = r.ReadBytes('\n')
			line = append(first, line...)
		}
		if err == io.EOF {
			return nil
		} // Retry an incomplete last record after the next append.
		if err != nil {
			return err
		}
		var e struct {
			Type, ID, ParentID, CustomType string
			Message                        struct {
				Role, ToolCallID string
				Content          json.RawMessage
			}
			Data json.RawMessage
		}
		if err := json.Unmarshal(line, &e); err != nil {
			return err
		}
		if e.ID == "" {
			return errors.New("missing OMP entry ID")
		}
		if _, exists := s.entries[e.ID]; exists {
			return errors.New("ambiguous OMP entry ID")
		}
		n := journalNode{parent: e.ParentID, boundary: e.Type == "compaction" || e.Type == "reset_boundary"}
		if n.boundary {
			clear(s.entries)
			s.placements, s.reasoning, s.frames = nil, nil, nil
			if e.Type == "compaction" {
				s.frames = readCompactFrames(line)
			}
		}
		if e.Type == "message" && e.Message.Role == "toolResult" {
			var parts []struct{ Type, Text string }
			if json.Unmarshal(e.Message.Content, &parts) == nil && len(parts) == 1 && parts[0].Type == "text" {
				n.call = e.Message.ToolCallID
				n.source = sha256.Sum256([]byte(parts[0].Text))
			}
		}
		if e.Type == "custom" && e.CustomType == "shake-delta-v1" {
			var data struct{ Ops []shakeOp }
			if err := json.Unmarshal(e.Data, &data); err != nil {
				return err
			}
			for _, op := range data.Ops {
				if op.Kind == "toolResult" && op.Level == "elide" && op.Replacement != "" && op.ToolCallID != "" {
					n.ops = append(n.ops, op)
				}
			}
		}
		s.entries[e.ID] = n
		s.offset += int64(len(line))
	}
}

type resultProof struct {
	entry                 string
	original, replacement [32]byte
}

// Walk parents, not file order. A sibling's delta never attests a rewrite.
func (s *BranchSnapshot) proofs(b ompwire.Branch) (map[string]resultProof, bool) {
	info, err := os.Stat(s.Journal)
	if err != nil || !os.SameFile(info, s.file) || info.Size() < s.offset ||
		info.Size() == s.offset && !info.ModTime().Equal(s.file.ModTime()) {
		s.file, s.entries, s.placements, s.reasoning = nil, nil, nil, nil
		return nil, false
	}
	if info.Size() > s.offset {
		f, err := os.Open(s.Journal)
		if err != nil {
			return nil, false
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(opened, s.file) || s.read(f) != nil {
			s.file, s.entries, s.placements, s.reasoning = nil, nil, nil, nil
			s.retryAfter = time.Now().Add(time.Minute)
			return nil, false
		}
		s.file = opened
	}
	seen := make(map[string]bool)
	ops := make(map[string]shakeOp)
	proofs := make(map[string]resultProof)
	boundary := ""
	for id := b.Tip; id != ""; {
		n, ok := s.entries[id]
		if !ok || seen[id] {
			return nil, false
		}
		seen[id] = true
		if n.boundary {
			boundary = id
			break
		}
		for _, op := range n.ops {
			if _, exists := ops[op.EntryID]; !exists {
				ops[op.EntryID] = op
			}
		}
		if n.call != "" {
			call, _, _ := strings.Cut(n.call, "|")
			proof := resultProof{entry: id, original: n.source}
			if op, ok := ops[id]; ok && op.ToolCallID == n.call {
				proof.replacement = sha256.Sum256([]byte(op.Replacement))
			}
			if _, exists := proofs[call]; exists {
				proof = resultProof{}
			}
			proofs[call] = proof
		}
		id = n.parent
	}
	if boundary != b.Boundary {
		return nil, false
	}
	if b.Lineage != s.branch.Lineage || b.Boundary != s.branch.Boundary || !seen[s.branch.Tip] {
		s.placements, s.reasoning = nil, nil
		if s.frames != nil {
			s.frames.spans = nil
		}
	}
	s.branch = b
	return proofs, true
}

// Accept exactly the native serializer's text result, including its call ID.
// An altered status, additional fields, or an invented pointer stays literal.
func resultIdentity(raw []byte, id string, proof resultProof) ([32]byte, bool) {
	prefix := `{"type":"function_call_output","call_id":"` + id + `","output":`
	if proof.entry != "" && bytes.HasPrefix(raw, []byte(prefix)) && raw[len(raw)-1] == '}' {
		var text string
		if json.Unmarshal(raw[len(prefix):len(raw)-1], &text) == nil && raw[len(prefix)] == '"' {
			sum := sha256.Sum256([]byte(text))
			if sum == proof.original || sum == proof.replacement {
				return sha256.Sum256(append([]byte(proof.entry+"\x00"+id+"\x00"), proof.original[:]...)), sum != proof.original
			}
		}
	}
	return sha256.Sum256(raw), false
}

// ShakeAttestation binds an exact serializer replacement to the original text
// of a result already present at the previous forwarded branch tip.
func (s *BranchSnapshot) ShakeAttestation(session, journal, dir string, branch, previous ompwire.Branch) func(string, []byte, [32]byte) bool {
	if previous.Tip == "" || previous.Lineage != branch.Lineage || previous.Boundary != branch.Boundary {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.openSession(session, journal, dir) {
		return nil
	}
	proofs, ok := s.proofs(branch)
	if !ok {
		return nil
	}
	// Discard results added since the previous tip. If that tip is on a
	// sibling branch, the walk will never reach it.
	for id := branch.Tip; id != previous.Tip; {
		n, ok := s.entries[id]
		if !ok || n.boundary {
			return nil
		}
		if n.call != "" {
			call, _, _ := strings.Cut(n.call, "|")
			delete(proofs, call)
		}
		id = n.parent
	}
	return func(call string, raw []byte, source [32]byte) bool {
		proof := proofs[call]
		if proof.original != source || proof.replacement == ([32]byte{}) {
			return false
		}
		_, replaced := resultIdentity(raw, call, proof)
		return replaced
	}
}

func (s *BranchSnapshot) openSession(session, journal, dir string) bool {
	if s.file == nil {
		if time.Now().Before(s.retryAfter) {
			return false
		}
		s.Journal = journal
		if dir != "" {
			s.Journal = sessionJournal(dir, session)
		}
		if s.Journal == "" || s.Open() != nil || s.session != session {
			s.entries, s.file = nil, nil
			s.retryAfter = time.Now().Add(time.Minute)
			return false
		}
	}
	return s.session == session
}

// Capture only strict placements. An alias retains the archive's pending state
// for normal batch gating. Grants always use the original request anchors.
func (p Policy) replaySnapshot(ctx context.Context, store *archive.Store, session string, body []byte, items []item, units []archive.FoldOffer, strict []archive.FoldView, rewrite *frameRewrite) []archive.FoldView {
	s := p.snapshot
	if len(units) == 0 {
		return strict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(strict) == 0 && len(s.placements) == 0 && len(s.reasoning) == 0 && (s.frames == nil || len(s.frames.spans) == 0) {
		return strict
	}
	if !s.openSession(session, p.SnapshotJournal, p.SnapshotDir) {
		return strict
	}
	proofs, ok := s.proofs(p.branch)
	if !ok {
		return strict
	}
	base, skip := p.anchorLayout(body, items)
	prefix := sha256.New()
	positions := make(map[string]int)
	starts := make(map[int]int, len(units))
	ends := make(map[int]int, len(units))
	for i, u := range units {
		starts[u.First] = i
		ends[u.Past] = i
	}
	digests := make([][32]byte, len(items))
	before := make(map[int][32]byte)
	// A second elision of the same entry changes its marker, not the number
	// of elisions. Track the attested wire changes separately from identity.
	shaken := make([][32]byte, units[len(units)-1].Past+1)
	for i := base; i < units[len(units)-1].Past; i++ {
		it := items[i]
		shaken[i+1] = shaken[i]
		if len(skip) != 0 && i == skip[0] {
			skip = skip[1:]
			continue
		}
		raw := body[it.start:it.end]
		if it.kind == "result" {
			var replaced bool
			digests[i], replaced = resultIdentity(raw, it.callID, proofs[it.callID])
			if replaced {
				var step [96]byte
				copy(step[:], shaken[i][:])
				copy(step[32:], digests[i][:])
				proof := proofs[it.callID]
				copy(step[64:], proof.replacement[:])
				shaken[i+1] = sha256.Sum256(step[:])
			}
		} else {
			digests[i] = sha256.Sum256(raw)
		}
		if it.kind == "call" {
			if entry := proofs[it.callID].entry; entry != "" {
				positions[entry] = i
			}
			before[i] = [32]byte(prefix.Sum(nil))
		}
		if !bytes.HasPrefix(raw, []byte(`{"type":"reasoning",`)) {
			prefix.Write(digests[i][:])
		}
	}
	spanHash := func(first, past int) [32]byte {
		h := sha256.New()
		for _, d := range digests[first:past] {
			h.Write(d[:])
		}
		return [32]byte(h.Sum(nil))
	}
	if s.placements == nil {
		s.placements = make(map[string]snapshotSpan)
	}
	for _, v := range strict {
		for i := v.First; i < v.Past; i++ {
			if items[i].kind != "call" {
				continue
			}
			key := items[i].callID
			entry := proofs[key].entry
			if entry == "" {
				continue
			}
			s.placements[entry] = snapshotSpan{
				start: units[starts[v.First]].StartRef, end: units[ends[v.Past]].EndRef, ref: v.Ref,
				length: v.Past - v.First, prefix: before[i], content: spanHash(v.First, v.Past), offset: i - v.First, shake: shaken[v.Past],
			}
			break
		}
	}
	type binding struct {
		lo, hi int
		span   snapshotSpan
	}
	var candidates []binding
	bind := func(first int, span snapshotSpan) {
		past := first + span.length
		lo, left := starts[first]
		hi, right := ends[past]
		if !left || !right || lo > hi || units[lo].StartRef == span.start && units[hi].EndRef == span.end {
			return
		}
		j, _ := slices.BinarySearchFunc(strict, first, func(v archive.FoldView, n int) int { return v.Past - 1 - n })
		if j < len(strict) && strict[j].First < past {
			return
		}
		candidates = append(candidates, binding{lo, hi, span})
	}
	if p.branch.Lineage != "" {
		s.replayReasoning(body, items, units, strict, digests, starts, ends, bind)
	}
	for key, span := range s.placements {
		i, ok := positions[key]
		if !ok || before[i] != span.prefix {
			continue
		}
		first := i - span.offset
		past := first + span.length
		if first >= base && past <= len(items) && shaken[past] != span.shake && spanHash(first, past) == span.content {
			bind(first, span)
		}
	}
	if s.frames != nil && p.branch.Boundary != "" && s.frames.entryID == p.branch.Boundary && base < len(items) && items[base].user {
		root := items[base]
		s.frames.replay(body[root.start:root.end], base, digests, units, starts, ends, strict, bind)
		if s.frames.wire == digests[base] && s.frames.split.end > 0 {
			*rewrite = s.frames.split
			rewrite.start += root.start
			rewrite.end += root.start
		}
	}
	if len(candidates) == 0 {
		return strict
	}
	slices.SortStableFunc(candidates, func(a, b binding) int {
		if a.lo == b.lo {
			return b.hi - a.hi
		}
		return a.lo - b.lo
	})
	aliases := slices.Clone(units)
	wanted := make(map[int]snapshotSpan, len(candidates))
	next := 0
	for _, candidate := range candidates {
		if candidate.lo < next {
			continue
		}
		lo, hi, span := candidate.lo, candidate.hi, candidate.span
		aliases[lo].StartRef = span.start
		aliases[hi].EndRef = span.end
		wanted[units[lo].First] = span
		next = hi + 1
	}
	// Recheck liveness, pending state and group continuity in the archive.
	more, err := store.MatchHistoryFolds(ctx, session, aliases)
	if err != nil {
		return strict
	}
	old := len(strict)
	for _, v := range more {
		span, ok := wanted[v.First]
		if ok && span.ref == v.Ref && span.length == v.Past-v.First {
			strict = append(strict, v)
		}
	}
	if len(strict) > old {
		slices.SortFunc(strict, func(a, b archive.FoldView) int { return a.First - b.First })
		slog.InfoContext(ctx, "foldport snapshot replay", "session", session, "request_id", p.offerTrace.RequestID, "reused", len(strict)-old)
	}
	return strict
}

func snapshotReasoning(it item, raw []byte) bool {
	if it.kind != "" || it.user || it.callID != "" {
		return false
	}
	var types int
	var reasoning, hasRole bool
	return ompwire.Children(raw, '{', func(key string, _ int, value []byte) {
		switch key {
		case "type":
			types++
			kind, _ := stringField(value)
			reasoning = kind == "reasoning"
		case "role", "call_id":
			hasRole = true
		}
	}) && types == 1 && reasoning && !hasRole
}

func snapshotModel(body []byte) [32]byte {
	var model [32]byte
	var count int
	valid := ompwire.Children(bytes.TrimSpace(body), '{', func(key string, _ int, raw []byte) {
		if key == "model" {
			count++
			if name, ok := stringField(raw); ok && name != "" {
				model = sha256.Sum256([]byte(name))
			}
		}
	})
	if valid && count == 1 {
		return model
	}
	return [32]byte{}
}

// The visible prefix includes every nonreasoning item through the fold, with
// results hashed on the wire. A separate digest records reasoning and its
// positions so a model switch alone does not authorize a different anchor.
func (s *BranchSnapshot) replayReasoning(body []byte, items []item, units []archive.FoldOffer, strict []archive.FoldView, digests [][32]byte, starts, ends map[int]int, bind func(int, snapshotSpan)) {
	if len(strict) == 0 && len(s.reasoning) == 0 {
		return
	}
	model := snapshotModel(body)
	if model == ([32]byte{}) {
		return
	}
	visible, reasoning := sha256.New(), sha256.New()
	count, lastReasoning := 0, -1
	var position [8]byte
	for i, it := range items[:units[len(units)-1].Past] {
		raw := body[it.start:it.end]
		digest := digests[i]
		if it.kind == "result" || digest == ([32]byte{}) {
			digest = sha256.Sum256(raw)
		}
		if snapshotReasoning(it, raw) {
			binary.LittleEndian.PutUint64(position[:], uint64(count))
			reasoning.Write(position[:])
			reasoning.Write(digest[:])
			lastReasoning = i
			continue
		}
		visible.Write(digest[:])
		count++
		past := i + 1
		if _, ok := ends[past]; !ok {
			continue
		}
		if old, ok := s.reasoning[count]; ok && old.model != model {
			first := past - old.length
			if first > lastReasoning && old.prefix == [32]byte(visible.Sum(nil)) && old.content != [32]byte(reasoning.Sum(nil)) {
				bind(first, old.snapshotSpan)
			}
		}
		if len(strict) == 0 || strict[0].Past != past {
			continue
		}
		v := strict[0]
		strict = strict[1:]
		if s.reasoning == nil {
			s.reasoning = make(map[int]reasoningSpan)
		}
		s.reasoning[count] = reasoningSpan{
			snapshotSpan: snapshotSpan{
				start: units[starts[v.First]].StartRef, end: units[ends[v.Past]].EndRef, ref: v.Ref,
				length: v.Past - v.First, prefix: [32]byte(visible.Sum(nil)), content: [32]byte(reasoning.Sum(nil)),
			},
			model: model,
		}
	}
}
