package jev

import (
	"encoding/json"
	"regexp"
	"strings"

	"foldport/internal/toolresult"
)

// A literal shell word may be quoted as a whole. Expansions, escapes and
// arbitrary pipelines fall through to the ordinary tool-output policy.
const shellLiteral = `(?:[^\s;&|<>()'"$\\\x60]+|'[^'\r\n]+'|"[^"\r\n$\\\x60]+")`

var gitShowFile = regexp.MustCompile(`^git(?:[ \t]+(?:--no-pager|-C[ \t]+` + shellLiteral + `))*[ \t]+show(?:[ \t]+--no-color)?[ \t]+(` + shellLiteral + `)(?:[ \t]+--)?(?:[ \t]*\|[ \t]*(?:nl[ \t]+-ba|cat[ \t]+-n))?$`)

// Reflog and commit-message selectors can themselves contain a colon.
var gitBlobOperand = regexp.MustCompile(`^(?:[^:{}]+|\{[^}]*\})*:.+$`)

func isGitFileRead(tool, arguments string) bool {
	if !toolresult.IsShell(tool) {
		return false
	}
	var args struct {
		Command string `json:"command"`
		Cmd     string `json:"cmd"`
	}
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return false
	}
	command := args.Command
	if command == "" {
		command = args.Cmd
	}
	match := gitShowFile.FindStringSubmatch(strings.TrimSpace(command))
	if match == nil {
		return false
	}
	operand := match[1]
	if operand[0] == '\'' || operand[0] == '"' {
		operand = operand[1 : len(operand)-1]
	}
	return !strings.HasPrefix(operand, "-") && !strings.HasPrefix(operand, ":/") && gitBlobOperand.MatchString(operand)
}
