// Package toolresult recognizes model-visible tool receipts and runner logs.
// The input is decoded Responses text, not the JSON string literal on the wire.
package toolresult

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"regexp"
	"strings"

	"foldport/internal/archive"
)

type Disposition uint8

const (
	Data Disposition = iota
	Quiet
	Recovery
)

// IsShell accepts native tools and the OpenAI functions namespace. In
// particular, a user namespace or an arbitrary MCP server may also own a bash.
func IsShell(name string) bool {
	switch strings.TrimPrefix(name, "functions.") {
	case "bash", "Bash", "shell", "shell_command", "exec_command", "mcp__omp__bash":
		return true
	}
	return false
}

// OMP resolves a collision on a remote tool by adding foldport_, then _2,
// _3, etc. The actual MCP server advertises its original remote name.
func foldportTool(name, remote string) bool {
	name = strings.TrimPrefix(name, "functions.")
	if name == remote || name == "mcp__foldport__"+remote {
		return true
	}
	alias, ok := strings.CutPrefix(name, "foldport_")
	if !ok {
		return false
	}
	if alias == remote {
		return true
	}
	suffix, ok := strings.CutPrefix(alias, remote+"_")
	if !ok || len(suffix) == 0 || suffix[0] == '0' || suffix == "1" {
		return false
	}
	return strings.Trim(suffix, "0123456789") == ""
}

const SummaryTool = "foldport_submit_summary"

func IsSummarySubmission(name string) bool { return foldportTool(name, SummaryTool) }

func IsCompression(name string) bool { return foldportTool(name, "compress") }

func IsTaskCheckpoint(name string) bool { return foldportTool(name, "foldport_task_checkpoint") }

// IsRecovery identifies calls that deliberately read original archive data.
func IsRecovery(name string) bool {
	if isFoldportRecovery(name) {
		return true
	}
	switch strings.TrimPrefix(name, "functions.") {
	case "acp_retrieve", "acp_read_original_image", "mcp__bili__acp_retrieve", "mcp__bili__acp_read_original_image", "mcp__bili__decompress":
		return true
	}
	return false
}

func isFoldportRecovery(name string) bool {
	return foldportTool(name, "foldport_retrieve") || foldportTool(name, "foldport_retrieve_batch") || foldportTool(name, "foldport_expand")
}

func archiveRef(s string) bool {
	if len(s) != 25 || !strings.HasPrefix(s, "fp_") {
		return false
	}
	var digest [16]byte
	n, err := base64.RawURLEncoding.Strict().Decode(digest[:], []byte(s[3:]))
	return err == nil && n == len(digest)
}

func compressReceipt(output string) bool {
	d := json.NewDecoder(strings.NewReader(output))
	if !consume(d, json.Delim('{')) || !consume(d, "refs") || !consume(d, json.Delim('[')) || !d.More() {
		return false
	}
	for d.More() {
		tok, err := d.Token()
		ref, ok := tok.(string)
		if err != nil || !ok || !archiveRef(ref) {
			return false
		}
	}
	if !consume(d, json.Delim(']')) || !consume(d, json.Delim('}')) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func summaryReceipt(output string) bool {
	var receipt struct {
		Results []struct {
			Ref   string `json:"ref"`
			Error string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(output), &receipt); err != nil || len(receipt.Results) == 0 {
		return false
	}
	for _, r := range receipt.Results {
		if r.Error != "" || !archiveRef(r.Ref) {
			return false
		}
	}
	return true
}

func consume(d *json.Decoder, want json.Token) bool {
	tok, err := d.Token()
	return err == nil && tok == want
}

// Classify requires positive evidence of success. A nonzero exit, an unknown
// stdout line, or an extra field in a shell envelope keeps the result as data.
func Classify(name, arguments, output string) Disposition {
	if IsRecovery(name) {
		return Recovery
	}
	if archive.IsToolPointer(output) {
		return Recovery
	}
	if IsCompression(name) && compressReceipt(output) || IsSummarySubmission(name) && summaryReceipt(output) {
		return Recovery
	}
	if !IsShell(name) {
		return Data
	}
	text := strings.TrimSpace(output)
	if strings.HasPrefix(text, "{") {
		if len(text) <= 8192 && quietEnvelope(text) {
			return Quiet
		}
		return Data
	}
	var runner workflow
	var identified, success, payload bool
	for text = output; text != ""; {
		line, rest, _ := strings.Cut(text, "\n")
		text = rest
		line = strings.TrimSuffix(line, "\r")
		switch {
		case strings.TrimSpace(line) == "":
		case !payload && (line == "(no output, exit code 0)" || line == "Exit code: 0" || line == "Process exited with code 0" || line == "Command exited with code 0"):
			success = true
		case !payload && success && (line == "Output:" || line == "Final output:"):
			payload = true // Everything after the Codex preamble is command output.
		case !payload && (line == "Reset before the next call: set -e off." || shellMetadata.MatchString(line)):
		default:
			if !identified {
				runner = commandWorkflow(arguments)
				identified = true
			}
			switch runner.line(line) {
			case other, report:
				return Data
			case total:
				success = true
			}
		}
	}
	if success {
		return Quiet
	}
	return Data
}

var shellMetadata = regexp.MustCompile(`^(?:Wall time: [0-9]+(?:\.[0-9]+)? seconds?|Chunk ID: [a-fA-F0-9]+|Original token count: 0)$`)

func quietEnvelope(text string) bool {
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	success, valid := statusFields(d, false)
	_, err := d.Token()
	return valid && success && err == io.EOF
}

// Visit every field, including duplicates. An empty final stdout cannot mask
// earlier data, and a later zero exit cannot override an earlier failure.
func statusFields(d *json.Decoder, metadata bool) (success, valid bool) {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false, false
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return false, false
		}
		if key == "metadata" && !metadata {
			ok, valid := statusFields(d, true)
			if !valid {
				return false, false
			}
			success = success || ok
			continue
		}
		v, err := d.Token()
		if err != nil {
			return false, false
		}
		switch key {
		case "exit_code", "exitCode", "returncode", "code":
			if v != json.Number("0") && v != "0" {
				return false, false
			}
			success = true
		case "status":
			switch v {
			case "ok", "success", "succeeded", "passed", json.Number("0"):
				success = true
			case "completed", "exited": // A completed process can exit unsuccessfully.
			default:
				return false, false
			}
		case "success", "ok":
			if v != true {
				return false, false
			}
			success = true
		case "stdout", "stderr", "output", "error":
			s, isString := v.(string)
			if v != nil && !(isString && strings.TrimSpace(s) == "") {
				return false, false
			}
		case "duration", "duration_ms", "duration_seconds", "wall_time", "wall_time_seconds":
			n, ok := v.(json.Number)
			if !ok || strings.HasPrefix(string(n), "-") {
				return false, false
			}
		default:
			return false, false
		}
	}
	tok, err := d.Token()
	return success, err == nil && tok == json.Delim('}')
}
