package jev

import (
	"strings"
	"testing"
)

func TestBrowserRunExcerpt(t *testing.T) {
	const head = "ok\nreturn: "
	const metadata = "\n\n[browseros-neo session: receipt. Pass this exact value to continue.]\n"
	const fence = "\n```json\n"
	const fields = `{"ok":true,"session":"receipt","logs":["Error from the page console"],"output":{"id":"keep-output"},"value":`
	const last = "}\n```\n\n[took 1s]"

	const echo = `{
  "controls": [{"text":"提交 \u003cnow\u003e", "ref":"e17"}],
  "count": 9007199254740993
}`
	const value = `{"count":9007199254740993,"controls":[{"ref":"e17","text":"提交 <now>"}]}`
	full := head + echo + metadata + fence + fields + value + last
	want := "ok" + metadata + fence + fields + value + last
	if got := browserRunExcerpt(full, 0); got != want {
		t.Fatalf("deduplication changed bytes outside the return echo:\n%s", got)
	}

	for _, example := range []struct{ name, text string }{
		{"different large integer", head + echo + metadata + fence + fields + strings.Replace(value, "9007199254740993", "9007199254740992", 1) + last},
		{"duplicate key", head + `{"ref":"e18","ref":"e17"}` + metadata + fence + fields + `{"ref":"e17"}` + last},
		{"reordered action list", head + `["e17","e18"]` + metadata + fence + fields + `["e18","e17"]` + last},
		{"invalid Unicode equals replacement only after decoding", head + `"\ud800"` + metadata + fence + fields + `"\ufffd"` + last},
		{"different session", strings.Replace(full, "session: receipt.", "session: another.", 1)},
		{"truncated", head + echo + metadata + fence + fields + value},
		{"text after JSON", head + echo + " incomplete" + metadata + fence + fields + value + last},
		{"multiple return blocks", head + echo + "\nreturn: " + echo + metadata + fence + fields + value + last},
		{"unique data only", fence + fields + value + last},
	} {
		t.Run(example.name, func(t *testing.T) {
			if excerpt := browserRunExcerpt(example.text, 0); excerpt != "" {
				t.Fatalf("unexpected shortening: %q", excerpt)
			}
		})
	}
	if excerpt := browserRunExcerpt(full, len(full)-len(want)); excerpt != "" {
		t.Fatalf("a view without savings was selected: %q", excerpt)
	}
}
