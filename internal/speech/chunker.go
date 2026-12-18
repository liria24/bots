package speech

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxChunkRunes keeps VOICEVOX synthesis inputs small so ONNX Runtime memory stays bounded.
	DefaultMaxChunkRunes = 90
	// HardMaxChunkRunes enforces the strict <= 100 character cap per /synthesis call.
	HardMaxChunkRunes = 100
	minChunkRunes     = 40
)

var (
	codeBlockPattern   = regexp.MustCompile("(?s)```.*?```")
	inlineCodePattern  = regexp.MustCompile("`[^`]+`")
	urlPattern         = regexp.MustCompile(`https?://\S+`)
	customEmojiPattern = regexp.MustCompile(`<a?:([a-zA-Z0-9_]+):\d+>`)
	mentionPattern     = regexp.MustCompile(`<(@!?|@&|#)\d+>`)
	whitespacePattern  = regexp.MustCompile(`\s+`)
)

// SanitizeDiscordText cleans Discord-specific formatting (code blocks, URLs, custom emoji, mentions,
// Unicode emoji, variation selectors) into natural spoken Japanese text before prosody chunking.
func SanitizeDiscordText(raw string) string {
	s := codeBlockPattern.ReplaceAllString(raw, " コード省略 ")
	s = inlineCodePattern.ReplaceAllString(s, " コード省略 ")
	s = urlPattern.ReplaceAllString(s, " URL省略 ")
	s = customEmojiPattern.ReplaceAllString(s, " $1 ")
	s = mentionPattern.ReplaceAllString(s, " ")
	s = stripEmojiAndSymbols(s)
	s = whitespacePattern.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func stripEmojiAndSymbols(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	var lastWritten rune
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
			writeRune('！')
			continue
		case '❓', '❔':
			writeRune('？')
			continue
		}

		if isStrippedEmojiOrModifier(r) {
			continue
		}
		writeRune(r)
	}

	return b.String()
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
	cleaned := SanitizeDiscordText(raw)
	if cleaned == "" {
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
