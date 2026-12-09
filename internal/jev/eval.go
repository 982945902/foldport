package jev

import (
	"encoding/json"
	"strconv"
	"strings"

	"foldport/internal/archive"
)

const (
	evalScriptMinBytes      = 1 << 10
	evalScriptKey           = "foldport:eval-script:"
	evalScriptVersion       = ".eval2"
	legacyEvalScriptVersion = ".eval1"
)

type evalScript struct {
	call   *exchange
	code   span
	source string
	row    int
	value  []byte
}

func readEvalScript(x *exchange) (evalScript, bool) {
	if x.typ != "function_call" || x.tool != "eval" || x.callMeta[1] != "" ||
		!x.eligible || x.ambiguous || len(x.args) <= evalScriptMinBytes || !restorable(x.args, x.arguments.data) {
		return evalScript{}, false
	}
	args, ok := (span{data: []byte(x.args)}).object()
	if !ok || args.text("language") != "js" {
		return evalScript{}, false
	}
	code := args["code"]
	source, ok := code.str()
	if !ok || len(source) <= evalScriptMinBytes || !restorable(source, code.data) {
		return evalScript{}, false
	}
	return evalScript{call: x, code: code, source: source}, true
}

func (s evalScript) original() archive.Original {
	return archive.Original{Kind: "tool_call", Text: s.source}
}

// The call proof already hashes all arguments. Bind the script to the paired
// result's identity, independently of whether its output can be archived.
func (x *exchange) evalProof() string {
	return x.proof(archive.Original{Kind: "tool_call"})
}

func (x *exchange) matchesEvalProof(saved string) bool {
	if !x.eligible || x.ambiguous {
		return false
	}
	switch {
	case strings.HasSuffix(saved, evalScriptVersion):
		return saved == x.evalProof()+evalScriptVersion
	case strings.HasSuffix(saved, legacyEvalScriptVersion):
		original, ok := x.original()
		return ok && saved == x.proof(original)+legacyEvalScriptVersion
	}
	return false
}

func (s evalScript) replacement(ref, tool string) []byte {
	preview := "// [Foldport archived eval script: " + ref + "]\n" +
		"// Historical preview only. Before reusing this script, retrieve the complete original with " + tool + `({"ref":"` + ref + `"}).` + "\n" +
		"// Source excerpt: " + strconv.Quote(head(s.source, 256))
	code, _ := json.Marshal(preview)
	var args strings.Builder
	args.Grow(len(s.call.args) - len(s.code.data) + len(code))
	args.WriteString(s.call.args[:s.code.at])
	args.Write(code)
	args.WriteString(s.call.args[s.code.at+len(s.code.data):])
	value, _ := json.Marshal(args.String())
	return value
}
