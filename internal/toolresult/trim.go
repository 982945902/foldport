package toolresult

import (
	"fmt"
	"regexp"
	"strings"
)

// LineRange is an inclusive pair of 1-based source line numbers.
type LineRange []int

func ValidRanges(ranges []LineRange, lines int) bool {
	if len(ranges) == 0 || len(ranges) > 32 {
		return false
	}
	end := 0
	for _, r := range ranges {
		if len(r) != 2 || r[0] <= end || r[1] < r[0] || r[1] > lines {
			return false
		}
		end = r[1]
	}
	return true
}

var diagnostic = regexp.MustCompile(`(?i)\b(?:error|fatal|warn(?:ing)?|traceback|exception|failed|panic|exit(?:ed)? (?:with )?(?:code|status))\b|^\s+(?:at\s|File ")`)

// ProtectDiagnostics restores the first exact copy of each diagnostic even if
// the model skipped it. Different arguments, paths and numbers stay distinct.
func ProtectDiagnostics(text string, ranges []LineRange) []LineRange {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if !ValidRanges(ranges, len(lines)) {
		return nil
	}
	keep := make([]bool, len(lines))
	for _, r := range ranges {
		for i := r[0] - 1; i < r[1]; i++ {
			keep[i] = true
		}
	}
	keep[0], keep[len(keep)-1] = true, true
	seen := make(map[string]bool)
	for i, line := range lines {
		if diagnostic.MatchString(line) && !seen[line] {
			seen[line], keep[i] = true, true
		}
	}
	var protected []LineRange
	for i, retained := range keep {
		if !retained {
			continue
		}
		if i == 0 || !keep[i-1] {
			protected = append(protected, LineRange{i + 1, i + 1})
		} else {
			protected[len(protected)-1][1] = i + 1
		}
	}
	return protected
}

// TrimLines reconstructs a view from source bytes and a validated selection.
// Only omitted spans gain a marker. Selected lines keep their original bytes.
func TrimLines(text string, ranges []LineRange) string {
	lines := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		lines++
	}
	if !ValidRanges(ranges, lines) {
		return ""
	}
	var out strings.Builder
	line, previous := 1, 0
	for _, span := range ranges {
		if span[0] > previous+1 {
			fmt.Fprintf(&out, "[Foldport omitted source lines %d–%d]\n", previous+1, span[0]-1)
		}
		for ; line <= span[1]; line++ {
			_, tail, _ := strings.Cut(text, "\n")
			if line >= span[0] {
				out.WriteString(text[:len(text)-len(tail)])
			}
			text = tail
		}
		previous = span[1]
	}
	if previous < lines {
		fmt.Fprintf(&out, "[Foldport omitted source lines %d–%d]\n", previous+1, lines)
	}
	return out.String()
}
