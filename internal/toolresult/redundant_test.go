package toolresult

import (
	"fmt"
	"strings"
	"testing"
)

func TestRunnerExcerpt(t *testing.T) {
	const args = `{"command":"go test -v ./..."}`
	var input, outcomes strings.Builder
	for i := range 60 {
		fmt.Fprintf(&input, "=== RUN   TestParse/Case%d\r\n", i)
		line := fmt.Sprintf("    --- PASS: TestParse/Case%d (0.%03ds)\r\n", i, i)
		input.WriteString(line)
		outcomes.WriteString(line)
	}
	const tail = "=== RUN   TestUnpaired\r\n--- PASS: TestDifferent (0.12s)\r\nPASS\r\nok\tproject/pkg\t0.136s"
	input.WriteString(tail)
	got := RunnerExcerpt("functions.bash", args, input.String(), 185)
	if !strings.HasPrefix(got, outcomes.String()+tail) || !strings.Contains(got, "60 RUN") {
		t.Fatalf("lost an outcome, duration or unmatched start: %q", got)
	}
	const line = "test queue::handles_unexpected_shutdown ... ok\n"
	const total = "test result: ok. 120 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.83s\n"
	got = RunnerExcerpt("bash", `{"cmd":"cargo test"}`, strings.Repeat(line, 120)+total, 185)
	if !strings.HasPrefix(got, line) || !strings.Contains(got, "119 more times") || !strings.HasSuffix(got, total) {
		t.Fatalf("repetition count or summary missing: %q", got)
	}
	for _, tc := range []struct{ name, arguments, output string }{
		{"read", args, input.String()},
		{"foreign.bash", args, input.String()},
		{"bash", `{"cmd":"go test && cat report"}`, input.String()},
		{"bash", `{"cmd":"git show HEAD:path"}`, input.String()},
		{"bash", args, input.String() + "\n--- FAIL: TestCase (0.00s)"},
		{"bash", args, input.String() + "\nwarning: deprecated"},
		{"bash", args, input.String() + "\nProcess running with session ID 18"},
		{"bash", args, input.String() + "\nExit code: 1"},
		{"bash", args, "unique evidence\n" + input.String()},
		{"bash", args, strings.Repeat("=== RUN   TestRunning\n", 100)},
		{"bash", args, strings.Repeat("PASS\n", 8)},
	} {
		if got := RunnerExcerpt(tc.name, tc.arguments, tc.output, 185); got != "" {
			t.Errorf("compressed protected %s %s: %q", tc.name, tc.arguments, got)
		}
	}
}
