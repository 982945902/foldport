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
	argumentProofVersion    = ".arg1"
)

type evalScript struct {
	call   *exchange
	code   span
	source string
	row    int
	value  []byte
	legacy bool
}

func readEvalScript(x *exchange) (evalScript, bool) {
	if x.typ != "function_call" || x.callMeta[1] != "" ||
		!x.eligible || x.ambiguous || len(x.args) <= evalScriptMinBytes {
		return evalScript{}, false
	}
	switch x.tool {
	case "eval", "bash", "edit", "write":
	default:
		return evalScript{}, false
	}
	if !restorable(x.args, x.arguments.data) {
		return evalScript{}, false
	}
	args, ok := (span{data: []byte(x.args)}).object()
	if !ok {
		return evalScript{}, false
	}
	var key string
	language := args.text("language")
	switch x.tool {
	case "eval":
		switch language {
		case "js", "py":
		default:
			return evalScript{}, false
		}
		key = "code"
	case "bash":
		key = "command"
	case "edit":
		key = "input"
	case "write":
		if strings.TrimSpace(args.text("path")) == "" {
			return evalScript{}, false
		}
		key = "content"
	}
	code := args[key]
	source, ok := code.str()
	if !ok || len(source) <= evalScriptMinBytes || !restorable(source, code.data) {
		return evalScript{}, false
	}
	legacy := x.tool == "eval" && language == "js"
	if !legacy {
		if _, complete := x.argumentResult(); !complete || !supportedArgumentFields(x.tool, key, args) {
			return evalScript{}, false
		}
	}
	return evalScript{call: x, code: code, source: source, legacy: legacy}, true
}

// Only known options can accompany a replacement payload. Service and
// background controls are excluded because the response may be a launch receipt.
func supportedArgumentFields(tool, payload string, args fields) bool {
	for key, value := range args {
		if key == payload {
			continue
		}
		switch {
		case key == "i" && tool != "eval", key == "path" && tool == "write",
			(key == "language" || key == "title") && tool == "eval":
			if _, ok := value.str(); !ok {
				return false
			}
		case key == "timeout" && (tool == "eval" || tool == "bash"):
			var timeout int
			if string(value.data) == "null" || json.Unmarshal(value.data, &timeout) != nil {
				return false
			}
		case key == "pty" && tool == "bash", key == "reset" && tool == "eval":
			if raw := string(value.data); raw != "true" && raw != "false" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (s evalScript) original() archive.Original {
	return archive.Original{Kind: "tool_call", Text: s.source}
}

// The call proof already hashes all arguments. Bind the script to the paired
// result's identity, independently of whether its output can be archived.
func (x *exchange) evalProof() string {
	return x.proof(archive.Original{Kind: "tool_call"})
}

func (x *exchange) allowsArgumentView(lastUser int) bool {
	return x.resultIndex < lastUser || x.resultMeta[2] == "completed"
}

func (x *exchange) argumentResult() (archive.Original, bool) {
	if string(x.output.data) == `""` {
		return archive.Original{Kind: "tool"}, true
	}
	return x.original()
}

func (s evalScript) proof() string {
	if !s.legacy {
		original, _ := s.call.argumentResult()
		return s.call.proof(original) + argumentProofVersion
	}
	return s.call.evalProof() + evalScriptVersion
}

func (s evalScript) matchesProof(saved string) bool {
	return s.legacy != strings.HasSuffix(saved, argumentProofVersion) && s.call.matchesEvalProof(saved)
}

func (x *exchange) matchesEvalProof(saved string) bool {
	if !x.eligible || x.ambiguous {
		return false
	}
	switch {
	case strings.HasSuffix(saved, argumentProofVersion):
		original, ok := x.argumentResult()
		return ok && saved == x.proof(original)+argumentProofVersion
	case strings.HasSuffix(saved, evalScriptVersion):
		return saved == x.evalProof()+evalScriptVersion
	case strings.HasSuffix(saved, legacyEvalScriptVersion):
		original, ok := x.original()
		return ok && saved == x.proof(original)+legacyEvalScriptVersion
	}
	return false
}

func (s evalScript) replacement(ref, tool string) []byte {
	var preview string
	if s.legacy {
		preview = "// [Foldport archived eval script: " + ref + "]\n" +
			"// Historical preview only. Before reusing this script, retrieve the complete original with " + tool + `({"ref":"` + ref + `"}).` + "\n" +
			"// Source excerpt: " + strconv.Quote(head(s.source, 256))
	} else {
		preview = "# [Foldport archived " + s.call.tool + " argument: " + ref + "]\n" +
			"# Historical preview only. Retrieve the exact argument before reuse with " + tool + `({"ref":"` + ref + `"}).`
	}
	code, _ := json.Marshal(preview)
	var args strings.Builder
	args.Grow(len(s.call.args) - len(s.code.data) + len(code))
	args.WriteString(s.call.args[:s.code.at])
	args.Write(code)
	args.WriteString(s.call.args[s.code.at+len(s.code.data):])
	value, _ := json.Marshal(args.String())
	return value
}
