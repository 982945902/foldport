package contextops

import (
	"fmt"
	"strconv"
	"strings"
)

type sampledHunk struct {
	old, new string
	header   string
	removed  sampleRow
	added    sampleRow
	first    bool
}

func sampleDiff(text string, budget int) string {
	if !strings.Contains(text, "@@ -") || !strings.Contains(text, "+++ ") {
		return ""
	}
	var groups [3][2][]sampledHunk
	var h sampledHunk
	var old, new string
	var first bool
	files, hunks, minus, plus := 0, 0, 0, 0
	finish := func() {
		if h.removed.text != "" || h.added.text != "" {
			level := max(h.removed.rank, h.added.rank)
			group := 1
			if h.first {
				group = 0
			}
			if len(groups[level][group]) < 32 {
				groups[level][group] = append(groups[level][group], h)
			}
		}
		h = sampledHunk{}
	}
	for rest := text; rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			finish()
			old, new = "", ""
		case old != "" && new != "" && strings.HasPrefix(line, "@@ -"):
			finish()
			var ok bool
			minus, plus, ok = hunkCounts(line)
			if ok {
				h = sampledHunk{old: old, new: new, header: line, first: first}
				hunks++
				first = false
			}
		case h.header != "" && (minus > 0 || plus > 0):
			if line == "" {
				continue
			}
			var change *sampleRow
			switch line[0] {
			case '-':
				minus--
				change = &h.removed
			case '+':
				plus--
				change = &h.added
			case ' ':
				minus--
				plus--
			}
			if change != nil {
				content := line[1:]
				rank, focus := diagnostic(content)
				if change.text == "" || rank > change.rank {
					*change = sampleRow{text: line, rank: rank, focus: focus + 1}
				}
			}
		case strings.HasPrefix(line, "--- "):
			finish()
			old, new = line, ""
		case old != "" && new == "" && strings.HasPrefix(line, "+++ "):
			new = line
			files++
			first = true
		}
	}
	finish()
	var out strings.Builder
	fmt.Fprintf(&out, "%s%d files, %d hunks\n", diffSample, files, hunks)
	heading := out.Len()
	old, new = "", ""
	for level := len(groups) - 1; level >= 0; level-- {
		for _, group := range groups[level] {
			for _, h := range group {
				room := budget - out.Len()
				if room < 48 {
					break
				}
				if h.old != old || h.new != new {
					// Reserve room for the hunk and both changed lines even
					// when paths include long timestamps or directory names.
					for _, path := range []string{h.old, h.new} {
						n := room / 5
						if len(path) <= n {
							out.WriteString(path)
						} else {
							head := prefix(path, n/3)
							out.WriteString(head)
							out.WriteString("…")
							out.WriteString(suffix(path, n-len(head)-len("…")))
						}
						out.WriteByte('\n')
					}
					old, new = h.old, h.new
				}
				room = budget - out.Len()
				out.WriteString(focusedExcerpt(h.header, 0, room/3))
				out.WriteByte('\n')
				room = budget - out.Len()
				for _, row := range []sampleRow{h.removed, h.added} {
					if row.text == "" {
						continue
					}
					n := budget - out.Len() - 2
					if row.text[0] == '-' && h.added.text != "" {
						n = room/2 - 2
					}
					out.WriteByte(row.text[0])
					out.WriteString(focusedExcerpt(row.text[1:], row.focus-1, n))
					out.WriteByte('\n')
				}
			}
		}
	}
	if heading == out.Len() {
		return ""
	}
	return out.String()
}

func hunkCounts(line string) (int, int, bool) {
	old, rest, ok := strings.Cut(strings.TrimPrefix(line, "@@ -"), " +")
	if !ok {
		return 0, 0, false
	}
	newRange, _, ok := strings.Cut(rest, " @@")
	if !ok {
		return 0, 0, false
	}
	count := func(r string) (int, bool) {
		start, size, hasSize := strings.Cut(r, ",")
		n, err := strconv.Atoi(start)
		if err != nil || n < 0 {
			return 0, false
		}
		if !hasSize {
			return 1, true
		}
		n, err = strconv.Atoi(size)
		return n, err == nil && n >= 0
	}
	minus, a := count(old)
	plus, b := count(newRange)
	return minus, plus, a && b
}
