package textutil

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// ClampRunes truncates s to at most maxRunes runes, appending '…' when truncated.
func ClampRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

// TruncateRunes truncates s to at most maxRunes runes without appending an ellipsis.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// JoinLinesWithinLimit joins lines after header without exceeding maxRunes,
// appending a "-# 他 N 件" footer when lines are omitted.
func JoinLinesWithinLimit(header string, lines []string, maxRunes int) string {
	var b strings.Builder
	b.WriteString(header)
	used := utf8.RuneCountInString(header)
	for i, line := range lines {
		extra := utf8.RuneCountInString(line)
		if i > 0 {
			extra++ // '\n'
		}
		remNote := ""
		if i < len(lines)-1 {
			remNote = fmt.Sprintf("\n-# 他 %d 件", len(lines)-i)
		}
		if used+extra+utf8.RuneCountInString(remNote) > maxRunes {
			fmt.Fprintf(&b, "\n-# 他 %d 件", len(lines)-i)
			break
		}
		if i > 0 {
			b.WriteByte('\n')
			used++
		}
		b.WriteString(line)
		used += utf8.RuneCountInString(line)
	}
	return b.String()
}
