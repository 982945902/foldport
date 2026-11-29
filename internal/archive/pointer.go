package archive

import (
	"regexp"
	"strings"
)

const ToolHeader = "[Foldport archived tool output: "

const logLabel = "[Pruned build/test log]\n"

// LogView retains diagnostic lines inline. The ref addresses the complete original.
func LogView(ref, tool, excerpt string) string {
	header := ToolHeader + ref + "]\n"
	if tool != "" {
		header += tool + `({"ref":"` + ref + `"})` + "\n"
	}
	return header + logLabel + excerpt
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
	return ok && retrievalFunction.MatchString(tool) && (!more || strings.HasPrefix(preview, logLabel) || preview != "" && !strings.ContainsRune(preview, '\n'))
}
