package speech

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/liria24/bots/internal/platform/store"
)

const (
	// MaxDictEntriesPerGuild caps per-guild dictionary entries to bound CPU cost per message.
	MaxDictEntriesPerGuild = 200
	// MaxGuildDictEntries is kept as an alias for PR #6 compatibility.
	MaxGuildDictEntries = MaxDictEntriesPerGuild
	// MaxDictPatternRunes caps pattern length (literal or RE2 regex).
	MaxDictPatternRunes = 128
	// MaxDictReplacementRunes caps replacement length.
	MaxDictReplacementRunes = 128
	// MaxDictResultRunes caps post-dictionary expanded text length before chunking.
	MaxDictResultRunes = 2000
	// MaxDictExpansionRunes is kept as an alias for PR #6 compatibility.
	MaxDictExpansionRunes = HardMaxChunkRunes * 10
)

// DictRule is a validated, precompiled guild dictionary replacement rule.
type DictRule struct {
	EntryID     int64
	Pattern     string
	Reading     string // Legacy PR #6 alias for Replacement.
	Replacement string
	IsRegex     bool
	Priority    int
	compiled    *regexp.Regexp
}

func validateAndCompilePattern(pattern string, isRegex bool) (*regexp.Regexp, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, errors.New("単語／パターンは空にできません")
	}
	if utf8.RuneCountInString(pattern) > MaxDictPatternRunes {
		return nil, fmt.Errorf("パターンは %d 文字以内で指定してください", MaxDictPatternRunes)
	}
	if isRegex {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("正規表現が不正です: %w", err)
		}
		if re.MatchString("") {
			return nil, errors.New("空文字に一致する正規表現は登録できません")
		}
		return re, nil
	}
	return nil, nil
}

// ValidateDictPattern verifies that pattern is non-empty, within rune bounds,
// and (when isRegex is true) compiles cleanly with RE2 without matching empty strings.
func ValidateDictPattern(pattern string, isRegex bool) error {
	_, err := validateAndCompilePattern(pattern, isRegex)
	return err
}

// ValidateAndCompileDictEntry validates length constraints and compiles RE2 regexes
// via Go's standard regexp package (guaranteeing linear-time execution without ReDoS)
// while rejecting patterns that match empty strings.
func ValidateAndCompileDictEntry(entry store.TTSDictEntry) (DictRule, error) {
	pattern := strings.TrimSpace(entry.Pattern)
	compiled, err := validateAndCompilePattern(pattern, entry.IsRegex)
	if err != nil {
		return DictRule{}, err
	}
	if utf8.RuneCountInString(entry.Replacement) > MaxDictReplacementRunes {
		return DictRule{}, fmt.Errorf("読み替え後の文字列は %d 文字以内で指定してください", MaxDictReplacementRunes)
	}

	return DictRule{
		EntryID:     entry.EntryID,
		Pattern:     pattern,
		Replacement: entry.Replacement,
		Reading:     entry.Replacement,
		IsRegex:     entry.IsRegex,
		Priority:    entry.Priority,
		compiled:    compiled,
	}, nil
}

func (r DictRule) effectiveReplacement() string {
	if r.Replacement != "" {
		return r.Replacement
	}
	return r.Reading
}

// ApplyDictRules applies rules sequentially in slice order (priority DESC, entry_id ASC),
// enforces MaxDictResultRunes during expansion, and normalizes whitespace.
func ApplyDictRules(text string, rules []DictRule) string {
	if text == "" || len(rules) == 0 {
		return text
	}
	out := text
	for _, r := range rules {
		if r.Pattern == "" {
			continue
		}
		rep := r.effectiveReplacement()
		var (
			next      string
			truncated bool
		)
		if r.IsRegex {
			re := r.compiled
			if re == nil {
				compiled, err := regexp.Compile(r.Pattern)
				if err != nil || compiled.MatchString("") {
					continue
				}
				re = compiled
			}
			next, truncated = replaceAllRegexBounded(out, re, rep, MaxDictResultRunes)
		} else {
			next, truncated = replaceAllLiteralBounded(out, r.Pattern, rep, MaxDictResultRunes)
		}
		out = next
		if truncated {
			break
		}
		if len(out) > MaxDictResultRunes && utf8.RuneCountInString(out) > MaxDictResultRunes {
			out = truncateRunes(out, MaxDictResultRunes)
			break
		}
	}
	return collapseWhitespace(out)
}

func writeRunesBounded(b *strings.Builder, s string, written, maxRunes int) (int, bool) {
	if s == "" {
		return written, written >= maxRunes
	}
	remaining := maxRunes - written
	if remaining <= 0 {
		return written, true
	}
	if len(s) <= remaining {
		b.WriteString(s)
		return written + utf8.RuneCountInString(s), false
	}
	count := 0
	for i, r := range s {
		if count >= remaining {
			b.WriteString(s[:i])
			return maxRunes, true
		}
		_ = r
		count++
	}
	b.WriteString(s)
	return written + count, false
}

func replaceAllLiteralBounded(s, old, repl string, maxRunes int) (string, bool) {
	if old == "" || s == "" {
		return s, false
	}
	first := strings.Index(s, old)
	if first < 0 {
		return s, false
	}
	var b strings.Builder
	b.Grow(min(len(s), maxRunes*4))
	written := 0
	pos := 0
	for {
		idx := first
		if pos > 0 {
			idx = strings.Index(s[pos:], old)
		}
		if idx < 0 {
			var truncated bool
			written, truncated = writeRunesBounded(&b, s[pos:], written, maxRunes)
			return b.String(), truncated
		}
		var truncated bool
		written, truncated = writeRunesBounded(&b, s[pos:pos+idx], written, maxRunes)
		if truncated {
			return b.String(), true
		}
		written, truncated = writeRunesBounded(&b, repl, written, maxRunes)
		if truncated {
			return b.String(), true
		}
		pos += idx + len(old)
	}
}

func replaceAllRegexBounded(s string, re *regexp.Regexp, repl string, maxRunes int) (string, bool) {
	if s == "" {
		return s, false
	}
	if repl == "" {
		return re.ReplaceAllString(s, ""), false
	}
	matches := re.FindAllStringSubmatchIndex(s, maxRunes+1)
	if len(matches) == 0 {
		return s, false
	}
	var b strings.Builder
	b.Grow(min(len(s), maxRunes*4))
	var expandBuf []byte
	written := 0
	pos := 0
	for _, loc := range matches {
		var truncated bool
		written, truncated = writeRunesBounded(&b, s[pos:loc[0]], written, maxRunes)
		if truncated {
			return b.String(), true
		}
		expandBuf = re.ExpandString(expandBuf[:0], repl, s, loc)
		written, truncated = writeRunesBounded(&b, string(expandBuf), written, maxRunes)
		if truncated {
			return b.String(), true
		}
		pos = loc[1]
	}
	if len(matches) == maxRunes+1 {
		// Remaining input after maxRunes+1 matches: keep bounded prefix only.
		_, truncated := writeRunesBounded(&b, s[pos:], written, maxRunes)
		return b.String(), truncated
	}
	_, truncated := writeRunesBounded(&b, s[pos:], written, maxRunes)
	return b.String(), truncated
}

// ApplyDictionary applies literal rules (longest-first) and regex rules to text (PR #6 compatibility).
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
		if la, lb := utf8.RuneCountInString(a.Pattern), utf8.RuneCountInString(b.Pattern); la != lb {
			return cmp.Compare(lb, la)
		}
		return cmp.Compare(a.Pattern, b.Pattern)
	})

	ordered := append(literals, regexes...)
	return ApplyDictRules(text, ordered)
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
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

// DictCache caches compiled per-guild DictRules in memory and invalidates on edits.
type DictCache struct {
	store  store.TTSConfigStore
	logger *slog.Logger

	mu      sync.RWMutex
	version atomic.Uint64
	rules   map[string][]DictRule
}

// NewDictCache creates a DictCache backed by st.
func NewDictCache(st store.TTSConfigStore, logger *slog.Logger) *DictCache {
	if logger == nil {
		logger = slog.Default()
	}
	return &DictCache{
		store:  st,
		logger: logger.With(slog.String("component", "speech-dict")),
		rules:  make(map[string][]DictRule),
	}
}

// Get returns compiled rules for guildID ordered by priority DESC, entry_id ASC.
func (c *DictCache) Get(ctx context.Context, guildID string) []DictRule {
	if c == nil || c.store == nil || guildID == "" {
		return nil
	}
	c.mu.RLock()
	cached, ok := c.rules[guildID]
	c.mu.RUnlock()
	if ok {
		return cached
	}

	loadVer := c.version.Load()
	entries, err := c.store.ListTTSDictEntries(ctx, guildID)
	if err != nil {
		c.logger.Warn("failed to load guild dictionary", slog.String("guild_id", guildID), slog.Any("err", err))
		return nil
	}
	compiled := make([]DictRule, 0, len(entries))
	for _, e := range entries {
		rule, err := ValidateAndCompileDictEntry(e)
		if err != nil {
			c.logger.Warn("skipping invalid dict entry",
				slog.String("guild_id", guildID),
				slog.Int64("entry_id", e.EntryID),
				slog.Any("err", err),
			)
			continue
		}
		compiled = append(compiled, rule)
	}

	c.mu.Lock()
	if c.version.Load() == loadVer {
		c.rules[guildID] = compiled
	}
	c.mu.Unlock()
	return compiled
}

// Invalidate drops cached compiled rules for guildID so the next message reloads from SQLite.
func (c *DictCache) Invalidate(guildID string) {
	if c == nil {
		return
	}
	c.version.Add(1)
	c.mu.Lock()
	delete(c.rules, guildID)
	c.mu.Unlock()
}
