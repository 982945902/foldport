package history

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"foldport/internal/archive"
)

// OMP spends its image allowance newest first. An incoming screenshot can
// evict the oldest snapcompact frames from an otherwise unchanged first item.
// Only committed placements use this equivalence. Grants still hash the wire.
type compactFrames struct {
	entryID    string
	split      frameRewrite
	summary    [32]byte
	frames     [][32]byte
	wire, text [32]byte
	spans      map[int]frameSpan // keyed by exclusive end in the current compact epoch
}

type frameSpan struct {
	snapshotSpan
	wire [32]byte
}

func readCompactFrames(line []byte) *compactFrames {
	var entry struct {
		ID, Method, Summary string
		PreserveData        struct {
			Snapcompact struct {
				Frames []struct{ Data, MimeType string }
			}
		}
	}
	if json.Unmarshal(line, &entry) != nil || entry.Method != "snapcompact" || entry.Summary == "" {
		return nil
	}
	frames := entry.PreserveData.Snapcompact.Frames
	if len(frames) == 0 {
		return nil
	}
	f := &compactFrames{entryID: entry.ID, summary: sha256.Sum256([]byte(entry.Summary)), frames: make([][32]byte, len(frames))}
	for i, frame := range frames {
		digest, ok := strings.CutPrefix(frame.Data, "blob:sha256:")
		if !ok || frame.MimeType != "image/png" || len(digest) != 64 {
			return nil
		}
		if _, err := hex.Decode(f.frames[i][:], []byte(digest)); err != nil {
			return nil
		}
	}
	return f
}

type frameRewrite struct {
	start, end int
	marker     string
}

func omission(n int) string {
	plural := "s"
	if n == 1 {
		plural = ""
	}
	return fmt.Sprintf(`{"type":"input_text","text":"[%d image%s omitted: provider image limit]"}`, n, plural)
}

// OMP can evict previously discarded frames and newly displaced frames in
// separate passes. Only accept exact markers accounting for the missing PNGs.
func omissionCount(part []byte) int {
	s, ok := strings.CutPrefix(string(part), `{"type":"input_text","text":"[`)
	if !ok {
		return 0
	}
	digits, _, ok := strings.Cut(s, " ")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 || string(part) != omission(n) {
		return 0
	}
	return n
}

// Responses serializes the text parts first, followed by surviving images.
// Match every retained PNG against its journal blob. All text (including the
// date/cwd reminder) must remain byte-identical apart from the exact drop count.
func (f *compactFrames) identify(raw []byte, wire [32]byte) bool {
	if wire == f.wire {
		return true
	}
	const head = `{"role":"user","content":`
	if !bytes.HasPrefix(raw, []byte(head)) || raw[len(raw)-1] != '}' {
		return false
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw[len(head):len(raw)-1], &parts) != nil {
		return false
	}
	n := len(parts)
	const img = `{"type":"input_image","detail":"auto","image_url":"data:image/png;base64,`
	for n > 0 && bytes.HasPrefix(parts[n-1], []byte(img)) {
		p := parts[n-1]
		idx := len(f.frames) - (len(parts) - n) - 1
		if idx < 0 || !bytes.HasSuffix(p, []byte(`"}`)) {
			return false
		}
		data := p[len(img) : len(p)-2]
		buf := make([]byte, base64.StdEncoding.DecodedLen(len(data)))
		size, err := base64.StdEncoding.Decode(buf, data)
		if err != nil || sha256.Sum256(buf[:size]) != f.frames[idx] {
			return false
		}
		n--
	}
	dropped := len(f.frames) - (len(parts) - n)
	var split frameRewrite
	lastText := n
	for left := dropped; left > 0; {
		if n == 0 {
			return false
		}
		count := omissionCount(parts[n-1])
		if count == 0 || count > left {
			return false
		}
		left -= count
		n--
	}
	if lastText-n > 1 {
		var markers []byte
		for i, part := range parts[n:lastText] {
			if i > 0 {
				markers = append(markers, ',')
			}
			markers = append(markers, part...)
		}
		start := bytes.LastIndex(raw, markers)
		if start < 0 {
			return false
		}
		split = frameRewrite{start, start + len(markers), omission(dropped)}
	}
	h := sha256.New()
	matched := false
	for i, p := range parts[:n] {
		var block struct{ Type, Text string }
		if json.Unmarshal(p, &block) != nil || block.Type != "input_text" {
			return false
		}
		if i < 2 && sha256.Sum256([]byte(block.Text)) == f.summary {
			matched = true
		}
		h.Write(p)
	}
	if !matched {
		return false
	}
	f.wire, f.text, f.split = wire, [32]byte(h.Sum(nil)), split
	return true
}

func (f *compactFrames) replay(raw []byte, base int, digests [][32]byte, units []archive.FoldOffer, starts, ends map[int]int, strict []archive.FoldView, bind func(int, snapshotSpan)) {
	if !f.identify(raw, digests[base]) {
		return
	}
	if f.spans == nil {
		f.spans = make(map[int]frameSpan)
	}
	for _, v := range strict {
		f.spans[v.Past] = frameSpan{snapshotSpan: snapshotSpan{start: units[starts[v.First]].StartRef, end: units[ends[v.Past]].EndRef, ref: v.Ref, length: v.Past - v.First}, wire: f.wire}
	}
	// Bind the entire prefix through the end, including assistant-only spans.
	// Never transfer a placement to a changed message, tool result or question.
	h := sha256.New()
	h.Write(f.text[:])
	for i := base + 1; i < units[len(units)-1].Past; i++ {
		h.Write(digests[i][:])
		span, ok := f.spans[i+1]
		if !ok {
			continue
		}
		prefix := [32]byte(h.Sum(nil))
		if span.prefix == ([32]byte{}) {
			span.prefix = prefix
			f.spans[i+1] = span
		} else if span.wire != f.wire && span.prefix == prefix {
			bind(i+1-span.length, span.snapshotSpan)
		}
	}
}
