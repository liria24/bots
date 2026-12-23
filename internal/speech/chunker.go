package speech

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultMaxChunkRunes keeps VOICEVOX synthesis inputs small so ONNX Runtime memory stays bounded.
	DefaultMaxChunkRunes = 90
	// HardMaxChunkRunes enforces the strict <= 100 character cap per /synthesis call.
	HardMaxChunkRunes = 100
	// DefaultMaxMessageChunks caps chunks queued per Discord message (appending "以下省略" when exceeded).
	DefaultMaxMessageChunks = 3
	minChunkRunes           = 40
	maxConsecutiveIdentical = 4
)

var (
	codeBlockPattern     = regexp.MustCompile("(?s)```.*?```")
	inlineCodePattern    = regexp.MustCompile("`[^`]+`")
	spoilerPattern       = regexp.MustCompile(`(?s)\|\|.+?\|\|`)
	markdownLinkPattern  = regexp.MustCompile(`\[([^\]]+)\]\(https?://[^)\s]+\)`)
	angleURLPattern      = regexp.MustCompile(`<https?://[^>\s]+>`)
	urlPattern           = regexp.MustCompile(`https?://\S+`)
	customEmojiPattern   = regexp.MustCompile(`<a?:([a-zA-Z0-9_]+):\d+>`)
	mentionPattern       = regexp.MustCompile(`<(@!?|@&|#)\d+>`)
	blockquotePattern    = regexp.MustCompile(`(?m)^>+\s?`)
	headingPattern       = regexp.MustCompile(`(?m)^#{1,3}\s+`)
	boldItalicPattern    = regexp.MustCompile(`(?s)\*\*\*(.+?)\*\*\*`)
	boldPattern          = regexp.MustCompile(`(?s)\*\*(.+?)\*\*`)
	underlinePattern     = regexp.MustCompile(`(?s)__(.+?)__`)
	strikethroughPattern = regexp.MustCompile(`(?s)~~(.+?)~~`)
	italicAsteriskPat    = regexp.MustCompile(`\*([^*\n]+)\*`)
	whitespacePattern    = regexp.MustCompile(`\s+`)
)

// SanitizeDiscordText cleans Discord-specific formatting (code blocks, spoilers, markdown links,
// URLs, custom emoji, mentions, markdown emphasis, Unicode emoji) into natural spoken Japanese text.
func SanitizeDiscordText(raw string) string {
	s := raw
	if strings.ContainsRune(s, '`') {
		if strings.Contains(s, "```") {
			s = codeBlockPattern.ReplaceAllString(s, " コード省略 ")
		}
		s = inlineCodePattern.ReplaceAllString(s, " コード省略 ")
	}
	if strings.Contains(s, "||") {
		s = spoilerPattern.ReplaceAllString(s, " 伏せ字 ")
	}
	if strings.ContainsRune(s, '[') && strings.Contains(s, "](http") {
		s = markdownLinkPattern.ReplaceAllString(s, " $1 ")
	}
	if strings.Contains(s, "<http") {
		s = angleURLPattern.ReplaceAllString(s, " URL省略 ")
	}
	if strings.Contains(s, "http") {
		s = urlPattern.ReplaceAllString(s, " URL省略 ")
	}
	if strings.ContainsRune(s, '<') {
		if strings.ContainsRune(s, ':') {
			s = customEmojiPattern.ReplaceAllStringFunc(s, func(match string) string {
				first := strings.IndexByte(match, ':')
				last := strings.LastIndexByte(match, ':')
				if first < 0 || last <= first {
					return " "
				}
				return " " + strings.ReplaceAll(match[first+1:last], "_", " ") + " "
			})
		}
		s = mentionPattern.ReplaceAllString(s, " ")
	}
	if strings.ContainsRune(s, '>') {
		s = blockquotePattern.ReplaceAllString(s, "")
	}
	if strings.ContainsRune(s, '#') {
		s = headingPattern.ReplaceAllString(s, "")
	}
	if strings.ContainsRune(s, '*') {
		s = boldItalicPattern.ReplaceAllString(s, "$1")
		s = boldPattern.ReplaceAllString(s, "$1")
	}
	if strings.Contains(s, "__") {
		s = underlinePattern.ReplaceAllString(s, "$1")
	}
	if strings.Contains(s, "~~") {
		s = strikethroughPattern.ReplaceAllString(s, "$1")
	}
	if strings.ContainsRune(s, '*') {
		s = italicAsteriskPat.ReplaceAllString(s, "$1")
	}
	s = stripEmojiAndSymbols(s)
	return collapseDuplicatePlaceholders(collapseWhitespace(s))
}

func collapseDuplicatePlaceholders(s string) string {
	if !strings.Contains(s, "URL省略") && !strings.Contains(s, "コード省略") && !strings.Contains(s, "伏せ字") {
		return s
	}
	fields := strings.Fields(s)
	if len(fields) <= 1 {
		return s
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(out) > 0 && out[len(out)-1] == f && (f == "URL省略" || f == "コード省略" || f == "伏せ字") {
			continue
		}
		out = append(out, f)
	}
	if len(out) == len(fields) {
		return s
	}
	return strings.Join(out, " ")
}

// capExcessiveRuneRuns caps 5+ consecutive identical non-digit runes to maxConsecutiveIdentical (4)
// AFTER dictionary substitution so numeric strings (e.g. "100000円") and regex dict rules are never broken.
func capExcessiveRuneRuns(s string) string {
	var (
		b         strings.Builder
		allocated bool
		prev      rune
		runLen    int
	)
	for i, r := range s {
		if r == prev && !unicode.IsDigit(r) {
			runLen++
			if runLen > maxConsecutiveIdentical {
				if !allocated {
					b.Grow(len(s))
					b.WriteString(s[:i])
					allocated = true
				}
				continue
			}
		} else {
			prev = r
			runLen = 1
		}
		if allocated {
			b.WriteRune(r)
		}
	}
	if !allocated {
		return s
	}
	return b.String()
}

func hasPronounceableRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

func collapseWhitespace(s string) string {
	// Fast path: return s directly if trimmed with only single ASCII spaces.
	needBuild := false
	prevSpace := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' {
			if prevSpace {
				needBuild = true
				break
			}
			prevSpace = true
			continue
		}
		if c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' || c >= 0x80 {
			if c < 0x80 {
				needBuild = true
				break
			}
			r, _ := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				needBuild = true
				break
			}
		}
		prevSpace = false
	}
	if !needBuild {
		if len(s) > 0 && prevSpace {
			needBuild = true
		} else {
			return s
		}
	}

	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				inSpace = true
			}
			continue
		}
		if inSpace && b.Len() > 0 {
			b.WriteByte(' ')
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

const maxConsecutiveCombiningMarks = 2

func stripEmojiAndSymbols(s string) string {
	var b strings.Builder
	allocated := false

	var lastWritten rune
	hasBase := false
	combiningCount := 0

	ensureBuilder := func(prefixEnd int) {
		if !allocated {
			b.Grow(len(s))
			b.WriteString(s[:prefixEnd])
			allocated = true
		}
	}

	for i, r := range s {
		switch r {
		case '❗', '❕', '‼', '⁉':
			ensureBuilder(i)
			hasBase = true
			combiningCount = 0
			if lastWritten != '！' {
				b.WriteRune('！')
				lastWritten = '！'
			}
			continue
		case '❓', '❔':
			ensureBuilder(i)
			hasBase = true
			combiningCount = 0
			if lastWritten != '？' {
				b.WriteRune('？')
				lastWritten = '？'
			}
			continue
		}

		if isStrippedEmojiOrModifier(r) || isStrippedControl(r) {
			ensureBuilder(i)
			continue
		}
		if isCombiningMark(r) {
			if !hasBase || combiningCount >= maxConsecutiveCombiningMarks {
				ensureBuilder(i)
				continue
			}
			combiningCount++
			if allocated {
				b.WriteRune(r)
			}
			continue
		}
		hasBase = true
		combiningCount = 0
		if (r == '！' || r == '？') && lastWritten == r {
			ensureBuilder(i)
			continue
		}
		if allocated {
			b.WriteRune(r)
		}
		lastWritten = r
	}

	if !allocated {
		return s
	}
	return b.String()
}

func isStrippedControl(r rune) bool {
	if unicode.Is(unicode.Cf, r) {
		return true
	}
	if unicode.Is(unicode.Cc, r) && r != '\t' && r != '\n' && r != '\r' {
		return true
	}
	return false
}

func isCombiningMark(r rune) bool {
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r)
}

func isStrippedEmojiOrModifier(r rune) bool {
	return (r >= 0xFE00 && r <= 0xFE0F) || // Variation Selectors
		(r >= 0xE0100 && r <= 0xE01EF) || // Variation Selectors Supplement
		r == 0x200D || // Zero Width Joiner
		r == 0x20E3 || // Combining Enclosing Keycap
		(r >= 0x1F3FB && r <= 0x1F3FF) || // Emoji Skin Tone Modifiers
		(r >= 0x1F1E6 && r <= 0x1F1FF) || // Regional Indicator Symbols
		(r >= 0x1F000 && r <= 0x1FAFF) || // Unicode Emoji / Pictographs / Extended-A
		(r >= 0x2600 && r <= 0x27BF) || // Miscellaneous Symbols & Dingbats
		(r >= 0x231A && r <= 0x231B) || // Watch / Hourglass
		(r >= 0x23E9 && r <= 0x23FA) || // Misc Technical Media/Transport Emoji
		(r >= 0x2B00 && r <= 0x2BFF) // Miscellaneous Symbols and Arrows
}

// ChunkText sanitizes Discord syntax and splits text into prosody-preserving chunks
// strictly <= HardMaxChunkRunes (100 runes).
func ChunkText(raw string, maxRunes int) []string {
	return ChunkTextWithRules(raw, nil, maxRunes)
}

// ChunkTextWithDictionary sanitizes Discord syntax, applies guild pronunciation rules (PR #6 API),
// and splits text into prosody-preserving chunks strictly <= HardMaxChunkRunes (100 runes).
func ChunkTextWithDictionary(raw string, maxRunes int, rules []DictRule) []string {
	cleaned := SanitizeDiscordText(raw)
	if cleaned == "" {
		return nil
	}
	if len(rules) > 0 {
		cleaned = ApplyDictionary(cleaned, rules)
		if cleaned == "" {
			return nil
		}
	}
	return chunkSanitizedText(cleaned, maxRunes)
}

// ChunkTextWithRules sanitizes Discord syntax, applies compiled guild dictionary rules in slice order
// (priority DESC, entry_id ASC), and splits the result into prosody-preserving chunks <= HardMaxChunkRunes.
func ChunkTextWithRules(raw string, rules []DictRule, maxRunes int) []string {
	cleaned := SanitizeDiscordText(raw)
	if cleaned == "" {
		return nil
	}
	if len(rules) > 0 {
		cleaned = ApplyDictRules(cleaned, rules)
		if cleaned == "" {
			return nil
		}
	}
	return chunkSanitizedText(cleaned, maxRunes)
}

func chunkSanitizedText(cleaned string, maxRunes int) []string {
	cleaned = capExcessiveRuneRuns(cleaned)
	if !hasPronounceableRune(cleaned) {
		return nil
	}

	if maxRunes <= 0 {
		maxRunes = DefaultMaxChunkRunes
	}
	if maxRunes < minChunkRunes {
		maxRunes = minChunkRunes
	}
	if maxRunes > HardMaxChunkRunes {
		maxRunes = HardMaxChunkRunes
	}

	sentences := splitOnDelimiters(cleaned, isSentenceBreak)
	var chunks []string

	var current strings.Builder
	currentRunes := 0

	flushCurrent := func() {
		txt := strings.TrimSpace(current.String())
		if txt != "" && hasPronounceableRune(txt) {
			chunks = append(chunks, txt)
		}
		current.Reset()
		currentRunes = 0
	}

	for _, sent := range sentences {
		sent = strings.TrimSpace(sent)
		if sent == "" {
			continue
		}
		sLen := utf8.RuneCountInString(sent)
		if sLen <= maxRunes {
			if currentRunes > 0 && currentRunes+1+sLen <= maxRunes {
				current.WriteByte(' ')
				current.WriteString(sent)
				currentRunes += 1 + sLen
			} else {
				flushCurrent()
				current.WriteString(sent)
				currentRunes = sLen
			}
			continue
		}

		// Sentence exceeds maxRunes: flush pending and break on clause punctuation first.
		flushCurrent()
		clauses := splitOnDelimiters(sent, isClauseBreak)
		for _, clause := range clauses {
			clause = strings.TrimSpace(clause)
			if clause == "" {
				continue
			}
			cLen := utf8.RuneCountInString(clause)
			if cLen <= maxRunes {
				needsSpace := currentRunes > 0 && !endsWithNoSpacePunct(current.String())
				extra := 0
				if needsSpace {
					extra = 1
				}
				if currentRunes > 0 && currentRunes+extra+cLen <= maxRunes {
					if needsSpace {
						current.WriteByte(' ')
					}
					current.WriteString(clause)
					currentRunes += extra + cLen
				} else {
					flushCurrent()
					current.WriteString(clause)
					currentRunes = cLen
				}
				continue
			}
			// Clause still exceeds maxRunes: hard-split by rune count using byte offsets.
			flushCurrent()
			segStart := 0
			segRunes := 0
			for i, r := range clause {
				if segRunes == maxRunes {
					if part := strings.TrimSpace(clause[segStart:i]); part != "" && hasPronounceableRune(part) {
						chunks = append(chunks, part)
					}
					segStart = i
					segRunes = 0
				}
				_ = r
				segRunes++
			}
			if segStart < len(clause) {
				if part := strings.TrimSpace(clause[segStart:]); part != "" && hasPronounceableRune(part) {
					chunks = append(chunks, part)
				}
			}
		}
	}
	flushCurrent()
	return chunks
}

// CapMessageChunks truncates long chunk lists to maxChunks, appending "以下省略" within HardMaxChunkRunes.
func CapMessageChunks(chunks []string, maxChunks int) []string {
	if maxChunks <= 0 || len(chunks) <= maxChunks {
		return chunks
	}
	const omitSuffix = " 以下省略"
	suffixRunes := utf8.RuneCountInString(omitSuffix)

	out := slices.Clone(chunks[:maxChunks])
	last := out[len(out)-1]
	if utf8.RuneCountInString(last)+suffixRunes <= HardMaxChunkRunes {
		out[len(out)-1] = last + omitSuffix
		return out
	}
	maxKeep := HardMaxChunkRunes - suffixRunes
	var b strings.Builder
	count := 0
	for _, r := range last {
		if count >= maxKeep {
			break
		}
		b.WriteRune(r)
		count++
	}
	out[len(out)-1] = strings.TrimSpace(b.String()) + omitSuffix
	return out
}

func splitOnDelimiters(s string, isBreak func(rune) bool) []string {
	var parts []string
	start := 0
	for i, r := range s {
		if isBreak(r) {
			end := i + utf8.RuneLen(r)
			if txt := strings.TrimSpace(s[start:end]); txt != "" {
				parts = append(parts, txt)
			}
			start = end
		}
	}
	if start < len(s) {
		if txt := strings.TrimSpace(s[start:]); txt != "" {
			parts = append(parts, txt)
		}
	}
	return parts
}

func isSentenceBreak(r rune) bool {
	switch r {
	case '。', '！', '？', '!', '?', '\n', '．':
		return true
	default:
		return false
	}
}

func isClauseBreak(r rune) bool {
	switch r {
	case '、', ',', '，', '・', ';', '；', ':', '：', ' ':
		return true
	default:
		return false
	}
}

func endsWithNoSpacePunct(s string) bool {
	r, size := utf8.DecodeLastRuneInString(s)
	if size == 0 {
		return true
	}
	switch r {
	case '、', '，', '・', '；', '：':
		return true
	default:
		return false
	}
}
