package speech

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// MaxDictPatternRunes limits per-rule dictionary pattern length.
	MaxDictPatternRunes = 100
	// MaxDictExpansionRunes caps total text expansion after applying dictionary rules.
	MaxDictExpansionRunes = HardMaxChunkRunes * 10
	// MaxGuildDictEntries caps pronunciation rules stored per guild.
	MaxGuildDictEntries = 200
)

// DictRule represents a literal or RE2 regex pronunciation replacement rule.
type DictRule struct {
	Pattern string
	Reading string
	IsRegex bool
}

// ValidateDictPattern verifies that pattern is non-empty, within rune bounds,
// and (when isRegex is true) compiles cleanly with RE2 without matching empty strings.
func ValidateDictPattern(pattern string, isRegex bool) error {
	if strings.TrimSpace(pattern) == "" {
		return errors.New("単語／パターンは空にできません")
	}
	if utf8.RuneCountInString(pattern) > MaxDictPatternRunes {
		return fmt.Errorf("パターンは %d 文字以内で指定してください", MaxDictPatternRunes)
	}
	if isRegex {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("正規表現が不正です: %w", err)
		}
		if re.MatchString("") {
			return errors.New("空文字に一致する正規表現は登録できません")
		}
	}
	return nil
}

// ApplyDictionary applies literal rules (longest-first) and regex rules to text,
// capping total expanded output to MaxDictExpansionRunes.
func ApplyDictionary(text string, rules []DictRule) string {
	if text == "" || len(rules) == 0 {
		return text
	}

	var literals []DictRule
	var regexes []DictRule
	for _, r := range rules {
		if r.Pattern == "" {
			continue
		}
		if r.IsRegex {
			regexes = append(regexes, r)
		} else {
			literals = append(literals, r)
		}
	}

	slices.SortFunc(literals, func(a, b DictRule) int {
		la := utf8.RuneCountInString(a.Pattern)
		lb := utf8.RuneCountInString(b.Pattern)
		if la != lb {
			return cmp.Compare(lb, la) // longest first
		}
		return cmp.Compare(a.Pattern, b.Pattern)
	})

	out := text
	for _, r := range literals {
		out = strings.ReplaceAll(out, r.Pattern, r.Reading)
	}
	for _, r := range regexes {
		re, err := regexp.Compile(r.Pattern)
		if err != nil || re.MatchString("") {
			continue
		}
		out = re.ReplaceAllString(out, r.Reading)
	}

	if utf8.RuneCountInString(out) > MaxDictExpansionRunes {
		var b strings.Builder
		count := 0
		for _, ch := range out {
			if count >= MaxDictExpansionRunes {
				break
			}
			b.WriteRune(ch)
			count++
		}
		out = b.String()
	}
	return out
}
