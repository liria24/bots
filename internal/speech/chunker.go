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
	DefaultMaxMessageChunks = 5
	minChunkRunes           = 40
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
	s := codeBlockPattern.ReplaceAllString(raw, " コード省略 ")
	s = inlineCodePattern.ReplaceAllString(s, " コード省略 ")
	s = spoilerPattern.ReplaceAllString(s, " 伏せ字 ")
	s = markdownLinkPattern.ReplaceAllString(s, " $1 ")
	s = angleURLPattern.ReplaceAllString(s, " URL省略 ")
	s = urlPattern.ReplaceAllString(s, " URL省略 ")
	s = customEmojiPattern.ReplaceAllStringFunc(s, func(match string) string {
		sub := customEmojiPattern.FindStringSubmatch(match)
		if len(sub) < 2 {
			return " "
		}
		return " " + strings.ReplaceAll(sub[1], "_", " ") + " "
	})
	s = mentionPattern.ReplaceAllString(s, " ")
	s = blockquotePattern.ReplaceAllString(s, "")
	s = headingPattern.ReplaceAllString(s, "")
	s = boldItalicPattern.ReplaceAllString(s, "$1")
	s = boldPattern.ReplaceAllString(s, "$1")
	s = underlinePattern.ReplaceAllString(s, "$1")
	s = strikethroughPattern.ReplaceAllString(s, "$1")
	s = italicAsteriskPat.ReplaceAllString(s, "$1")
	s = stripEmojiAndSymbols(s)
	s = whitespacePattern.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

const maxConsecutiveCombiningMarks = 2

func stripEmojiAndSymbols(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	var lastWritten rune
	hasBase := false
	combiningCount := 0
	writeRune := func(r rune) {
		if (r == '！' || r == '？') && lastWritten == r {
			return
		}
		b.WriteRune(r)
		lastWritten = r
	}

	for _, r := range s {
		switch r {
		case '❗', '❕', '‼', '⁉':
			hasBase = true
			combiningCount = 0
			writeRune('！')
			continue
		case '❓', '❔':
			hasBase = true
			combiningCount = 0
			writeRune('？')
			continue
		}

		if isStrippedEmojiOrModifier(r) || isStrippedControl(r) {
			continue
		}
		if isCombiningMark(r) {
			if !hasBase || combiningCount >= maxConsecutiveCombiningMarks {
				continue
			}
			combiningCount++
			b.WriteRune(r)
			continue
		}
		hasBase = true
		combiningCount = 0
		writeRune(r)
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
		if txt != "" {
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
				if currentRunes > 0 && currentRunes+cLen <= maxRunes {
					current.WriteString(clause)
					currentRunes += cLen
				} else {
					flushCurrent()
					current.WriteString(clause)
					currentRunes = cLen
				}
				continue
			}
			// Clause still exceeds maxRunes: hard-split by rune count.
			flushCurrent()
			runes := []rune(clause)
			for i := 0; i < len(runes); i += maxRunes {
				end := i + maxRunes
				if end > len(runes) {
					end = len(runes)
				}
				part := strings.TrimSpace(string(runes[i:end]))
				if part != "" {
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
	var buf strings.Builder
	for _, r := range s {
		buf.WriteRune(r)
		if isBreak(r) {
			if txt := strings.TrimSpace(buf.String()); txt != "" {
				parts = append(parts, txt)
			}
			buf.Reset()
		}
	}
	if txt := strings.TrimSpace(buf.String()); txt != "" {
		parts = append(parts, txt)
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
