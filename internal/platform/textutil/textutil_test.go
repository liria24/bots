package textutil

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClampAndTruncateRunes(t *testing.T) {
	if got := ClampRunes("あいうえお", 4); got != "あいう…" || utf8.RuneCountInString(got) != 4 {
		t.Fatalf("ClampRunes = %q (len=%d), want あいう…", got, utf8.RuneCountInString(got))
	}
	if got := ClampRunes("short", 10); got != "short" {
		t.Fatalf("ClampRunes short = %q, want short", got)
	}
	if got := TruncateRunes("あいうえお", 3); got != "あいう" {
		t.Fatalf("TruncateRunes = %q, want あいう", got)
	}
	if got := TruncateRunes("ab", 10); got != "ab" {
		t.Fatalf("TruncateRunes short = %q, want ab", got)
	}
}

func TestJoinLinesWithinLimit(t *testing.T) {
	var lines []string
	for i := range 60 {
		lines = append(lines, fmt.Sprintf("- item-%02d: %s", i, strings.Repeat("x", 45)))
	}
	joined := JoinLinesWithinLimit("**一覧**:\n", lines, 2000)
	if n := utf8.RuneCountInString(joined); n > 2000 {
		t.Fatalf("joined len = %d, want <= 2000", n)
	}
	if !strings.Contains(joined, "-# 他 ") {
		t.Fatalf("expected truncation summary footer, got %q", joined)
	}
}
