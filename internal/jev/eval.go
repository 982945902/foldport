package jev

import (
	"encoding/json"
	"strings"

	"foldport/internal/archive"
)

const (
	evalScriptMinBytes = 2 << 10
	evalScriptKey      = "foldport:eval-script:"
	evalScriptVersion  = ".eval1"
)

type evalScript struct {
	call   *exchange
	code   span
	source string
	row    int
	proof  string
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

func (s evalScript) replacement(ref, tool string) []byte {
	preview := "// [Foldport archived eval script: " + ref + "]\n" +
		"// Read the original with " + tool + `({"ref":"` + ref + `"}).` + "\n" +
		"// Source preview: " + head(s.source, 256)
	code, _ := json.Marshal(preview)
	var args strings.Builder
	args.Grow(len(s.call.args) - len(s.code.data) + len(code))
	args.WriteString(s.call.args[:s.code.at])
	args.Write(code)
	args.WriteString(s.call.args[s.code.at+len(s.code.data):])
	value, _ := json.Marshal(args.String())
	return value
}
