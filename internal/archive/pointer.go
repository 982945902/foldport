package archive

import (
	"encoding/json"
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

// These are host receipt markers, not general references to truncation in stdout.
var upstreamOmission = regexp.MustCompile(`(?m)^(?:` +
	`\[Foldport (?:archived tool output: |omitted source lines )|\[Trimmed tool output; |\[Pruned build/test log\]|` +
	`[Ww]arning: truncated output \(original token count: |\[Full output: |Full output saved to: |` +
	`\[(?:[Oo]utput truncated|[Tt]runcated output)(?:\]|:|\.)|\.\.\.\[alma compacted [0-9]+ chars` +
	`)|…[0-9]+ chars truncated…`)

// IncompleteToolOutput reports that the host delivered an excerpt or a receipt.
// Keep the whole receipt in the prompt so its original recovery directions survive.
func IncompleteToolOutput(text string) bool {
	return upstreamOmission.MatchString(text)
}

// ArchivedToolIncomplete inspects the stored host representation, including
// older archives of text-part arrays. Non-tool source can quote these markers.
func ArchivedToolIncomplete(kind, text string) bool {
	switch kind {
	case "tool", "tool_output", "toolResult":
		return IncompleteToolOutput(text)
	case "tool_parts":
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(text), &parts) == nil {
			for _, part := range parts {
				if IncompleteToolOutput(part.Text) {
					return true
				}
			}
		}
	}
	return false
}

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
