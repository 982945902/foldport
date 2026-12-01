package archive

import (
	"regexp"
	"strings"
)

const ToolHeader = "[Foldport archived tool output: "

const (
	logLabel  = "[Pruned build/test log]\n" // Recognize pointers emitted by older versions.
	trimLabel = "[Trimmed tool output; source line ranges may be omitted]\n"
)

// ToolExcerpt displays selected source lines beside a reference to the exact original.
func ToolExcerpt(ref, tool, excerpt string) string {
	return ToolHeader + ref + "]\n" + tool + `({"ref":"` + ref + `"})` + "\n" + trimLabel + excerpt
}

var retrievalFunction = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// IsToolPointer recognizes a complete native retrieval marker across profile changes.
func IsToolPointer(text string) bool {
	rest, ok := strings.CutPrefix(text, ToolHeader)
	if !ok {
		return false
	}
	ref, rest, ok := strings.Cut(rest, "]\n")
	if !ok || len(ref) != 25 || !strings.HasPrefix(ref, "fp_") {
		return false
	}
	for _, c := range ref[3:] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	if strings.HasPrefix(rest, logLabel) {
		return true
	}
	line, preview, more := strings.Cut(rest, "\n")
	tool, ok := strings.CutSuffix(line, `({"ref":"`+ref+`"})`)
	return ok && retrievalFunction.MatchString(tool) && (!more || strings.HasPrefix(preview, trimLabel) || strings.HasPrefix(preview, logLabel) || preview != "" && !strings.ContainsRune(preview, '\n'))
}
