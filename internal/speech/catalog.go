package speech

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liria24/bots/internal/platform/store"
)

const (
	// ProviderOpenJTalk selects the built-in local Open JTalk synthesizer (zero external cost).
	ProviderOpenJTalk = "openjtalk"
	// ProviderChibi selects the built-in lazy-loaded Chibi-TTS + Chibi-Yomi neural synthesizer.
	ProviderChibi = "chibi"
	// ProviderVoicevox selects the external Serverless voicevox-go inference server.
	ProviderVoicevox = "voicevox"

	// DefaultStyleID is Zundamon Normal (0.vvm).
	DefaultStyleID = 3
	// DefaultOpenJTalkVoiceID is Mei Normal (MMDAgent Example 1.8).
	DefaultOpenJTalkVoiceID = "mei_normal"
	// DefaultChibiVoiceID is Mio (chibi-tts-int8.gguf).
	DefaultChibiVoiceID = "mio"
)

// ChibiVoice describes a bundled Chibi-TTS speaker voice.
type ChibiVoice struct {
	ID   string
	Name string
}

var bundledChibiVoices = []ChibiVoice{
	{ID: "mio", Name: "ミオ（女性・標準）"},
	{ID: "yamato", Name: "ヤマト（男性・標準）"},
}

var chibiVoiceIndex = func() map[string]ChibiVoice {
	m := make(map[string]ChibiVoice, len(bundledChibiVoices))
	for _, v := range bundledChibiVoices {
		m[v.ID] = v
	}
	return m
}()

// ChibiVoices returns all bundled Chibi-TTS voices in canonical display order.
func ChibiVoices() []ChibiVoice {
	out := make([]ChibiVoice, len(bundledChibiVoices))
	copy(out, bundledChibiVoices)
	return out
}

// LookupChibiVoice looks up a bundled Chibi-TTS voice by ID.
func LookupChibiVoice(id string) (ChibiVoice, bool) {
	v, ok := chibiVoiceIndex[strings.ToLower(strings.TrimSpace(id))]
	return v, ok
}

// SearchChibiVoices returns matching Chibi-TTS voices up to limit (default 25).
func SearchChibiVoices(query string, limit int) []ChibiVoice {
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]ChibiVoice, 0, min(limit, len(bundledChibiVoices)))
	for _, v := range bundledChibiVoices {
		if q != "" && !strings.Contains(strings.ToLower(v.ID), q) && !strings.Contains(strings.ToLower(v.Name), q) {
			continue
		}
		out = append(out, v)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// OpenJTalkVoice describes a bundled local .htsvoice acoustic model.
type OpenJTalkVoice struct {
	ID      string
	Name    string
	RelPath string
}

var bundledOpenJTalkVoices = []OpenJTalkVoice{
	{ID: "mei_normal", Name: "メイ（ノーマル）", RelPath: "mei/mei_normal.htsvoice"},
	{ID: "mei_happy", Name: "メイ（ハッピー）", RelPath: "mei/mei_happy.htsvoice"},
	{ID: "mei_angry", Name: "メイ（怒り）", RelPath: "mei/mei_angry.htsvoice"},
	{ID: "mei_sad", Name: "メイ（悲しみ）", RelPath: "mei/mei_sad.htsvoice"},
	{ID: "mei_bashful", Name: "メイ（照れ）", RelPath: "mei/mei_bashful.htsvoice"},
	{ID: "takumi_normal", Name: "タクミ（ノーマル）", RelPath: "takumi/takumi_normal.htsvoice"},
	{ID: "takumi_happy", Name: "タクミ（ハッピー）", RelPath: "takumi/takumi_happy.htsvoice"},
	{ID: "takumi_angry", Name: "タクミ（怒り）", RelPath: "takumi/takumi_angry.htsvoice"},
	{ID: "takumi_sad", Name: "タクミ（悲しみ）", RelPath: "takumi/takumi_sad.htsvoice"},
	{ID: "nitech_jp_atr503_m001", Name: "ATR503（男性・標準）", RelPath: "nitech-jp-atr503-m001/nitech_jp_atr503_m001.htsvoice"},
}

var openJTalkVoiceIndex = func() map[string]OpenJTalkVoice {
	m := make(map[string]OpenJTalkVoice, len(bundledOpenJTalkVoices))
	for _, v := range bundledOpenJTalkVoices {
		m[v.ID] = v
	}
	return m
}()

var autoAssignPitchOffsets = []float64{-2.0, -1.5, -1.0, -0.5, 0.0, 0.5, 1.0, 1.5, 2.0}

// OpenJTalkVoices returns all 10 bundled Open JTalk voices in canonical display order.
func OpenJTalkVoices() []OpenJTalkVoice {
	out := make([]OpenJTalkVoice, len(bundledOpenJTalkVoices))
	copy(out, bundledOpenJTalkVoices)
	return out
}

// LookupOpenJTalkVoice looks up a bundled Open JTalk voice by ID.
func LookupOpenJTalkVoice(id string) (OpenJTalkVoice, bool) {
	v, ok := openJTalkVoiceIndex[strings.TrimSpace(id)]
	return v, ok
}

// SearchOpenJTalkVoices returns matching Open JTalk voices up to limit (default 25).
func SearchOpenJTalkVoices(query string, limit int) []OpenJTalkVoice {
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]OpenJTalkVoice, 0, min(limit, len(bundledOpenJTalkVoices)))
	for _, v := range bundledOpenJTalkVoices {
		if q != "" && !strings.Contains(strings.ToLower(v.ID), q) && !strings.Contains(strings.ToLower(v.Name), q) {
			continue
		}
		out = append(out, v)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// AssignOpenJTalkVoiceForUser deterministically maps a Discord user ID to one of the 10
// bundled Open JTalk voices and a subtle pitch offset (-2.0..+2.0 semitones).
func AssignOpenJTalkVoiceForUser(userID string) (voiceID string, pitchScale float64) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(userID))
	sum := h.Sum64()
	voice := bundledOpenJTalkVoices[sum%uint64(len(bundledOpenJTalkVoices))]
	pitch := autoAssignPitchOffsets[(sum>>16)%uint64(len(autoAssignPitchOffsets))]
	return voice.ID, pitch
}

// Style describes a VOICEVOX speaker style dynamically synced from voicevox-go.
type Style struct {
	ID          int
	SpeakerName string
	StyleName   string
	SpeakerUUID string
}

// DisplayName formats the speaker and style label for Discord UI choices and status responses.
func (s Style) DisplayName() string {
	if s.SpeakerName == "" {
		if s.StyleName != "" {
			return s.StyleName
		}
		return fmt.Sprintf("スタイル %d", s.ID)
	}
	if s.StyleName == "" {
		return s.SpeakerName
	}
	return fmt.Sprintf("%s（%s）", s.SpeakerName, s.StyleName)
}

var fallbackStyles = []Style{
	{ID: 3, SpeakerName: "ずんだもん", StyleName: "ノーマル"},
	{ID: 1, SpeakerName: "ずんだもん", StyleName: "あまあま"},
	{ID: 7, SpeakerName: "ずんだもん", StyleName: "ツンツン"},
	{ID: 5, SpeakerName: "ずんだもん", StyleName: "セクシー"},
	{ID: 2, SpeakerName: "四国めたん", StyleName: "ノーマル"},
	{ID: 0, SpeakerName: "四国めたん", StyleName: "あまあま"},
	{ID: 6, SpeakerName: "四国めたん", StyleName: "ツンツン"},
	{ID: 4, SpeakerName: "四国めたん", StyleName: "セクシー"},
	{ID: 8, SpeakerName: "春日部つむぎ", StyleName: "ノーマル"},
	{ID: 10, SpeakerName: "雨晴はう", StyleName: "ノーマル"},
}

// SpeakerCatalog caches dynamic VOICEVOX speakers in memory and SQLite without waking voicevox-go.
type SpeakerCatalog struct {
	store  *store.Store
	logger *slog.Logger
	nowFn  func() time.Time

	mu               sync.RWMutex
	styles           []Style
	byID             map[int]Style
	syncedFromServer bool
	lastSyncedAt     time.Time
}

// NewSpeakerCatalog loads cached speaker entries from SQLite (zero network calls) or falls back
// to minimal 0.vvm metadata until voicevox-go wakes up and syncs.
func NewSpeakerCatalog(st *store.Store, logger *slog.Logger) *SpeakerCatalog {
	if logger == nil {
		logger = slog.Default()
	}
	cat := &SpeakerCatalog{
		store:  st,
		logger: logger.With(slog.String("component", "speech-catalog")),
		nowFn:  time.Now,
		byID:   make(map[int]Style),
	}

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		entries, err := st.ListSpeakerCatalog(ctx)
		cancel()
		if err != nil {
			cat.logger.Warn("failed to load persisted speaker catalog", slog.Any("err", err))
		} else if len(entries) > 0 {
			loaded := make([]Style, 0, len(entries))
			var latest time.Time
			for _, e := range entries {
				loaded = append(loaded, Style{
					ID:          e.StyleID,
					SpeakerName: e.SpeakerName,
					StyleName:   e.StyleName,
					SpeakerUUID: e.SpeakerUUID,
				})
				if e.UpdatedAt.After(latest) {
					latest = e.UpdatedAt
				}
			}
			cat.setStyles(loaded, true, latest)
			return cat
		}
	}

	cat.setStyles(fallbackStyles, false, time.Time{})
	return cat
}

func (c *SpeakerCatalog) setStyles(styles []Style, synced bool, syncedAt time.Time) {
	copied := make([]Style, len(styles))
	copy(copied, styles)
	sort.Slice(copied, func(i, j int) bool {
		return copied[i].ID < copied[j].ID
	})
	idx := make(map[int]Style, len(copied))
	for _, s := range copied {
		idx[s.ID] = s
	}

	c.mu.Lock()
	c.styles = copied
	c.byID = idx
	c.syncedFromServer = synced
	c.lastSyncedAt = syncedAt
	c.mu.Unlock()
}

// UpdateFromSpeakers replaces the cached speaker catalog in memory and persists it to SQLite.
func (c *SpeakerCatalog) UpdateFromSpeakers(ctx context.Context, styles []Style) error {
	if len(styles) == 0 {
		return nil
	}
	now := c.nowFn().UTC()
	c.setStyles(styles, true, now)

	if c.store == nil {
		return nil
	}
	rows := make([]store.SpeakerCatalogEntry, 0, len(styles))
	for _, s := range styles {
		rows = append(rows, store.SpeakerCatalogEntry{
			StyleID:     s.ID,
			SpeakerName: s.SpeakerName,
			StyleName:   s.StyleName,
			SpeakerUUID: s.SpeakerUUID,
			UpdatedAt:   now,
		})
	}
	if err := c.store.ReplaceSpeakerCatalog(ctx, rows, now); err != nil {
		c.logger.Warn("failed to persist speaker catalog", slog.Any("err", err))
		return err
	}
	return nil
}

// UpdateFromSpeakersWithMeta replaces the cached speaker catalog in memory and atomically
// persists both tts_speaker_catalog and tts_catalog_meta in SQLite.
func (c *SpeakerCatalog) UpdateFromSpeakersWithMeta(ctx context.Context, styles []Style, meta store.TTSCatalogMeta) error {
	if len(styles) == 0 {
		return nil
	}
	now := meta.SyncedAt
	if now.IsZero() {
		now = c.nowFn().UTC()
	}
	meta.SyncedAt = now
	c.setStyles(styles, true, now)

	if c.store == nil {
		return nil
	}
	rows := make([]store.SpeakerCatalogEntry, 0, len(styles))
	for _, s := range styles {
		rows = append(rows, store.SpeakerCatalogEntry{
			StyleID:     s.ID,
			SpeakerName: s.SpeakerName,
			StyleName:   s.StyleName,
			SpeakerUUID: s.SpeakerUUID,
			UpdatedAt:   now,
		})
	}
	if err := c.store.ReplaceSpeakerCatalogWithMeta(ctx, rows, meta); err != nil {
		c.logger.Warn("failed to persist speaker catalog with meta", slog.Any("err", err))
		return err
	}
	return nil
}

// Lookup returns the cached style metadata for styleID.
func (c *SpeakerCatalog) Lookup(styleID int) (Style, bool) {
	c.mu.RLock()
	st, ok := c.byID[styleID]
	c.mu.RUnlock()
	return st, ok
}

// SpeakerGroup bundles all styles belonging to a single VOICEVOX speaker.
type SpeakerGroup struct {
	SpeakerName string
	SpeakerUUID string
	Styles      []Style
}

// PreferredStyle returns the speaker's "ノーマル" style if present, otherwise its first style.
func (g SpeakerGroup) PreferredStyle() Style {
	for _, st := range g.Styles {
		if st.StyleName == "ノーマル" {
			return st
		}
	}
	if len(g.Styles) > 0 {
		return g.Styles[0]
	}
	return Style{}
}

// Speakers returns cached VOICEVOX styles grouped by speaker name, preserving first-seen order
// based on style ID ascending.
func (c *SpeakerCatalog) Speakers() []SpeakerGroup {
	c.mu.RLock()
	defer c.mu.RUnlock()

	groups := make([]SpeakerGroup, 0)
	indexByName := make(map[string]int)
	for _, st := range c.styles {
		key := st.SpeakerName
		if key == "" {
			key = st.DisplayName()
		}
		if idx, ok := indexByName[key]; ok {
			groups[idx].Styles = append(groups[idx].Styles, st)
			continue
		}
		indexByName[key] = len(groups)
		groups = append(groups, SpeakerGroup{
			SpeakerName: key,
			SpeakerUUID: st.SpeakerUUID,
			Styles:      []Style{st},
		})
	}
	return groups
}

// StylesForSpeaker returns all styles matching speakerName ordered by ID ascending.
func (c *SpeakerCatalog) StylesForSpeaker(speakerName string) []Style {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var out []Style
	for _, st := range c.styles {
		key := st.SpeakerName
		if key == "" {
			key = st.DisplayName()
		}
		if key == speakerName {
			out = append(out, st)
		}
	}
	return out
}

// All returns a copy of all cached styles ordered by ID ascending.
func (c *SpeakerCatalog) All() []Style {
	c.mu.RLock()
	out := make([]Style, len(c.styles))
	copy(out, c.styles)
	c.mu.RUnlock()
	return out
}

// Search returns matching VOICEVOX styles up to limit (default 25).
func (c *SpeakerCatalog) Search(query string, limit int) []Style {
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	q := strings.ToLower(strings.TrimSpace(query))

	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make([]Style, 0, min(limit, len(c.styles)))
	for _, s := range c.styles {
		if q != "" {
			idStr := strconv.Itoa(s.ID)
			display := strings.ToLower(s.DisplayName())
			if !strings.Contains(display, q) && !strings.Contains(idStr, q) {
				continue
			}
		}
		out = append(out, s)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// IsSynced reports whether the catalog has been synced from voicevox-go at least once.
func (c *SpeakerCatalog) IsSynced() bool {
	c.mu.RLock()
	ok := c.syncedFromServer
	c.mu.RUnlock()
	return ok
}

// NeedsSync reports whether the catalog has never been synced or is older than ttl.
func (c *SpeakerCatalog) NeedsSync(now time.Time, ttl time.Duration) bool {
	c.mu.RLock()
	synced := c.syncedFromServer
	last := c.lastSyncedAt
	c.mu.RUnlock()
	if !synced || last.IsZero() {
		return true
	}
	if ttl <= 0 {
		return false
	}
	return now.Sub(last) >= ttl
}
