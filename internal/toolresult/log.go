package toolresult

import (
	"encoding/json"
	"regexp"
	"strings"
)

type workflow uint8

const (
	unknown workflow = iota
	goBuild
	goTest
	pytest
	cargoBuild
	cargoTest
)

// Recognize one literal invocation only. For example, go test -v ./...,
// python -m pytest -v, and cargo test --workspace qualify. The output of
// `go test && cat report.jsx` has two producers and stays on its normal path.
func commandWorkflow(arguments string) workflow {
	var args struct {
		Command string `json:"command"`
		Cmd     string `json:"cmd"`
	}
	if json.Unmarshal([]byte(arguments), &args) != nil || (args.Command != "" && args.Cmd != "") {
		return unknown
	}
	command := args.Command
	if command == "" {
		command = args.Cmd
	}
	for _, c := range command {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(" /._-:=,+@%\t", c) {
			continue
		}
		return unknown
	}
	words := strings.Fields(command)
	if len(words) > 1 && words[0] == "rtk" {
		words = words[1:]
	}
	if len(words) == 0 {
		return unknown
	}
	switch words[0] {
	case "pytest", "py.test":
		return pytest
	case "python", "python3":
		if len(words) >= 3 && words[1] == "-m" && words[2] == "pytest" {
			return pytest
		}
	case "go":
		if len(words) >= 2 {
			switch words[1] {
			case "build":
				return goBuild
			case "test":
				return goTest
			}
		}
	case "cargo":
		if len(words) >= 2 {
			switch words[1] {
			case "build":
				return cargoBuild
			case "test":
				return cargoTest
			}
		}
	}
	return unknown
}

type lineKind uint8

const (
	other    lineKind = iota // Preserve all unrecognized text and all diagnostics.
	progress                 // Repetitive runner-owned status without an outcome.
	passed                   // Successful per-test status.
	heading                  // Preserve runner metadata and item counts.
	total                    // Preserve the original success summary and timings.
	report                   // From this heading onward the runner may quote arbitrary captured output.
)

var (
	goDownload = regexp.MustCompile(`^go: downloading [[:alnum:]_./~!-]+ v[0-9][[:alnum:].+~-]*$`)
	goStart    = regexp.MustCompile(`^=== (?:RUN|PAUSE|CONT) +(?:Test|Benchmark|Example|Fuzz)\S*$`)
	goName     = regexp.MustCompile(`^=== NAME +(?:Test|Benchmark|Example|Fuzz)\S*$`)
	goPass     = regexp.MustCompile(`^ *--- PASS: (?:Test|Example|Fuzz)\S* \([0-9]+(?:\.[0-9]+)?s\)$`)
	goOK       = regexp.MustCompile(`^ok[ \t]+[[:alnum:]_./~-]+[ \t]+(?:[0-9]+(?:\.[0-9]+)?s|\(cached\))(?:[ \t]+coverage: [0-9.]+% of statements)?$`)
	goNoTests  = regexp.MustCompile(`^\?[ \t]+[[:alnum:]_./~-]+[ \t]+\[no test files\]$`)

	pytestPass    = regexp.MustCompile(`^[^[:space:]]+\.py::[^[:space:]]+[ \t]+PASSED(?:[ \t]+\[ *[0-9]{1,3}%\])?[ \t]*$`)
	pytestDots    = regexp.MustCompile(`^(?:[^[:space:]]+\.py +)?\.+ +\[ *[0-9]{1,3}%\][ \t]*$`)
	pytestCount   = regexp.MustCompile(`^(?:collecting \.\.\. )?collected [0-9]+ items?$`)
	pytestOK      = regexp.MustCompile(`^(?:=+ +)?[0-9]+ passed in [0-9]+(?:\.[0-9]+)?s(?: +\([0-9:]+\))?(?: +=+)?$`)
	pytestHeader  = regexp.MustCompile(`^(?:=+ test session starts =+|platform [a-z0-9_]+ -- Python [0-9][^[:space:]]*, pytest-[^[:space:]]+, pluggy-[^[:space:]]+(?: -- [^[:space:]]+)?|(?:cachedir|rootdir|configfile): [^[:space:]]+)$`)
	pytestPlugins = regexp.MustCompile(`^plugins: [\w.-]+-[0-9][\w.+-]*(?:, [\w.-]+-[0-9][\w.+-]*)*$`)
	pytestReport  = regexp.MustCompile(`^=+ (?:FAILURES|ERRORS|warnings summary|short test summary info) =+$`)

	cargoCompile  = regexp.MustCompile(`^ *(?:Compiling|Checking|Fresh) [a-zA-Z0-9_-]+ v[0-9][[:alnum:].+-]*(?: \([^()]+\))?$`)
	cargoFinished = regexp.MustCompile("^ *Finished (?:`[[:alnum:]_-]+`(?: profile)?|[[:alnum:]_-]+) \\[(?:unoptimized|optimized)(?: \\+ debuginfo)?\\] target\\(s\\) in (?:[0-9]+m )?[0-9]+(?:\\.[0-9]+)?s$")
	cargoRunning  = regexp.MustCompile(`^ *(?:Running (?:unittests )?[^[:space:]]+(?: \([^()]+\))?|Doc-tests [[:alnum:]_-]+)$`)
	cargoCount    = regexp.MustCompile(`^running [0-9]+ tests?$`)
	cargoPass     = regexp.MustCompile(`^test [[:alnum:]_:.-]+ \.\.\. ok$`)
	cargoOK       = regexp.MustCompile(`^test result: ok\. [0-9]+ passed; 0 failed; [0-9]+ ignored; [0-9]+ measured; [0-9]+ filtered out; finished in [0-9]+(?:\.[0-9]+)?s$`)
)

func (w workflow) line(s string) lineKind {
	if (w == goBuild || w == goTest) && goDownload.MatchString(s) {
		return progress
	}
	switch w {
	case goTest:
		switch {
		case goStart.MatchString(s):
			return progress
		case goPass.MatchString(s), goNoTests.MatchString(s):
			return passed
		case s == "PASS", goOK.MatchString(s):
			return total
		case goName.MatchString(s):
			return heading
		case strings.HasPrefix(s, "panic: "), strings.HasPrefix(s, "fatal error: "):
			return report
		}
	case pytest:
		switch {
		case pytestPass.MatchString(s), pytestDots.MatchString(s):
			return passed
		case pytestCount.MatchString(s), pytestHeader.MatchString(s), pytestPlugins.MatchString(s):
			return heading
		case pytestOK.MatchString(s):
			return total
		case pytestReport.MatchString(s):
			return report
		}
	case cargoBuild, cargoTest:
		switch {
		case cargoCompile.MatchString(s):
			return progress
		case cargoFinished.MatchString(s):
			if w == cargoTest {
				return heading
			}
			return total
		}
		if w == cargoTest {
			switch {
			case cargoRunning.MatchString(s), cargoCount.MatchString(s):
				return heading
			case cargoPass.MatchString(s):
				return passed
			case cargoOK.MatchString(s):
				return total
			case s == "failures:":
				return report
			}
		}
	}
	return other
}

// PruneLog returns a shorter display for recognized single-command workflows.
// An empty display with handled=true means the caller should show the literal
// original, including when the retained diagnostics exceed the inline budget.
func PruneLog(name, arguments, output string) (kept string, handled bool) {
	if !IsShell(name) {
		return "", false
	}
	runner := commandWorkflow(arguments)
	if runner == unknown {
		return "", false
	}
	if len(output) < 512 {
		return "", true
	}
	var b strings.Builder
	lines := 0
	sampled := false
	inReport := false
	for rest := output; rest != ""; {
		line, next, _ := strings.Cut(rest, "\n")
		raw := rest[:len(rest)-len(next)] // Preserve every retained byte, including CRLF and the final delimiter.
		rest = next
		lines++
		kind := other
		if !inReport {
			kind = runner.line(strings.TrimSuffix(line, "\r"))
			inReport = kind == report
		}
		if kind == progress || kind == passed {
			if sampled {
				continue
			}
			sampled = true // Keep one original example even for an all-progress log.
		}
		if len(raw) > 8192-b.Len() {
			return "", true
		}
		b.WriteString(raw)
	}
	if lines < 50 || len(output)-b.Len() < 256 || len(output)-b.Len() < len(output)/5 {
		return "", true
	}
	return b.String(), true
}
