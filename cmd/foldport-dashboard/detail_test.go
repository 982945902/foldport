package main

import (
	"strings"
	"testing"
)

func TestFoldPreview(t *testing.T) {
	if got := foldPreview("  \n\t  "); got != "" {
		t.Fatalf("blank preview = %q, want empty", got)
	}
	if got := foldPreview("CANN 9.2.1\n  verified on .101"); got != "CANN 9.2.1 verified on .101" {
		t.Fatalf("collapsed preview = %q", got)
	}
	long := strings.Repeat("验证通过的摘要内容", 10)
	got := foldPreview(long)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("expected truncated preview with ellipsis, got %q", got)
	}
	if len([]rune(got)) > 49 {
		t.Fatalf("preview too long (%d runes): %q", len([]rune(got)), got)
	}
}
