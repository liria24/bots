package speech

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isFractionBoundaryDisallowed(b byte) bool {
	if isASCIIDigit(b) {
		return true
	}
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
		return true
	}
	return b == '/' || b == ':' || b == '.' || b == '-' || b == '_'
}

// preprocessChibiText NFKC-normalizes text and expands standalone 2-part integer fractions
// (e.g. "1/4" -> "4分の1") that CTC-based chibi-yomi cannot read in reverse order.
// Dates (e.g. "2026/12/20"), multi-slash chains, URLs, and zero denominators are left untouched.
func preprocessChibiText(raw string) string {
	s := norm.NFKC.String(raw)
	if !strings.ContainsRune(s, '/') {
		return collapseWhitespace(s)
	}

	var b strings.Builder
	b.Grow(len(s) + 16)
	i := 0
	for i < len(s) {
		slash := strings.IndexByte(s[i:], '/')
		if slash < 0 {
			b.WriteString(s[i:])
			break
		}
		pos := i + slash

		// Scan numerator (1..3 ASCII digits immediately preceding '/').
		numStart := pos
		for numStart > i && isASCIIDigit(s[numStart-1]) {
			numStart--
		}
		numLen := pos - numStart

		// Scan denominator (1..3 ASCII digits immediately following '/').
		denEnd := pos + 1
		for denEnd < len(s) && isASCIIDigit(s[denEnd]) {
			denEnd++
		}
		denLen := denEnd - (pos + 1)

		valid := numLen >= 1 && numLen <= 3 && denLen >= 1 && denLen <= 3
		if valid && numStart > 0 {
			prevByte := s[numStart-1]
			if prevByte < utf8.RuneSelf && isFractionBoundaryDisallowed(prevByte) {
				valid = false
			}
		}
		if valid && denEnd < len(s) {
			nextByte := s[denEnd]
			if nextByte < utf8.RuneSelf && isFractionBoundaryDisallowed(nextByte) {
				valid = false
			}
		}

		if valid {
			denStr := s[pos+1 : denEnd]
			if denVal, err := strconv.Atoi(denStr); err == nil && denVal > 0 {
				numStr := s[numStart:pos]
				b.WriteString(s[i:numStart])
				b.WriteString(denStr)
				b.WriteString("分の")
				b.WriteString(numStr)
				i = denEnd
				continue
			}
		}

		b.WriteString(s[i : pos+1])
		i = pos + 1
	}
	return collapseWhitespace(b.String())
}
