package toolresult

import (
	"fmt"
	"regexp"
	"strings"
)

// RunnerExcerpt only removes exact repetitions and Go start records immediately
// confirmed by the same test's PASS. Keep every distinct outcome and duration.
// A diagnostic or unrecognized line anywhere disqualifies the whole log.
func RunnerExcerpt(name, arguments, text string, overhead int) string {
	if len(text) <= TrimByteThreshold || !IsShell(name) || Classify(name, arguments, text) != Quiet {
		return ""
	}
	runner := commandWorkflow(arguments)
	if runner == unknown {
		return ""
	}
	var out strings.Builder
	remaining, pending := text, text
	starts := 0
	for len(remaining) > 0 {
		line, rest, terminated := strings.Cut(remaining, "\n")
		if !terminated {
			break
		}
		current := strings.TrimSuffix(line, "\r")
		if runner == goTest && strings.HasPrefix(current, "=== RUN ") {
			next, _, _ := strings.Cut(rest, "\n")
			pass := strings.TrimSuffix(next, "\r")
			test := strings.TrimLeft(current[len("=== RUN "):], " ")
			passed, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimLeft(pass, " "), "--- PASS: "), " ")
			if test == passed && goPass.MatchString(pass) {
				out.WriteString(pending[:len(pending)-len(remaining)])
				starts++
				pending, remaining = rest, rest
				continue
			}
		}
		record := remaining[:len(line)+1]
		repeats := 0
		for strings.HasPrefix(rest, record) {
			rest = rest[len(record):]
			repeats++
		}
		if repeats*len(record) > 64 {
			out.WriteString(pending[:len(pending)-len(remaining)+len(record)])
			fmt.Fprintf(&out, "[Previous line repeated %d more times]\n", repeats)
			pending = rest
		}
		remaining = rest
	}
	if len(text)-len(pending)-out.Len()-overhead < max(256, len(text)/10) {
		return ""
	}
	out.WriteString(pending)
	if starts > 0 {
		fmt.Fprintf(&out, "\n[Omitted %d RUN lines immediately before matching PASS lines]", starts)
	}
	if len(text)-out.Len()-overhead < max(256, len(text)/10) {
		return ""
	}
	return out.String()
}

// HistoryTool excludes source reads, recovery, and arbitrary remote tools
// before hashing potentially large results.
func HistoryTool(name string) bool {
	switch strings.TrimPrefix(name, "functions.") {
	case "grep", "glob", "find", "ls":
		return true
	default:
		return IsShell(name)
	}
}

var searchFailure = regexp.MustCompile(`(?i)\b(?:failure|fail|denied|invalid|not found|no such file|timeout|timed out|aborted|cancelled|canceled|unavailable|errno|exited|killed)\b|"(?:success|ok)"\s*:\s*false|"(?:is_error|isError)"\s*:\s*true|"(?:exit_code|exitCode|returncode)"\s*:\s*"?-?[1-9]`)

// HistoryCandidate requires successful runner output for shell calls, even
// for byte-identical repeats. Native search results can also quote errors.
func HistoryCandidate(name, arguments, text string) bool {
	if IsShell(name) {
		return commandWorkflow(arguments) != unknown && Classify(name, arguments, text) == Quiet
	}
	return HistoryTool(name) && !diagnostic.MatchString(text) && !searchFailure.MatchString(text) && !strings.Contains(text, "[Foldport archived")
}
