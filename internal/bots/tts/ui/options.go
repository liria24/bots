package ui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/textutil"
	"github.com/liria24/bots/internal/speech"
)

// ClampChoiceName truncates Discord select/autocomplete labels to 100 runes.
func ClampChoiceName(s string) string {
	return textutil.TruncateRunes(s, 100)
}

// CapOptionsWithCurrent returns up to maxOpts items from items, prepending the matching
// current item if it would otherwise be truncated past maxOpts.
func CapOptionsWithCurrent[T any](items []T, maxOpts int, isCurrent func(T) bool) []T {
	if maxOpts <= 0 || len(items) <= maxOpts {
		return items
	}
	trimmed := make([]T, 0, maxOpts)
	found := false
	for _, it := range items[:maxOpts] {
		if isCurrent != nil && isCurrent(it) {
			found = true
		}
		trimmed = append(trimmed, it)
	}
	if !found && isCurrent != nil {
		for _, it := range items[maxOpts:] {
			if isCurrent(it) {
				trimmed = append([]T{it}, trimmed[:maxOpts-1]...)
				break
			}
		}
	}
	return trimmed
}

func FormatProviderName(provider string) string {
	switch provider {
	case speech.ProviderVoicevox:
		return "VOICEVOX"
	case speech.ProviderChibi:
		return "Chibi-TTS"
	default:
		return "Open JTalk"
	}
}

func NextProvider(cur string) string {
	switch cur {
	case speech.ProviderOpenJTalk:
		return speech.ProviderChibi
	case speech.ProviderChibi:
		return speech.ProviderVoicevox
	default:
		return speech.ProviderOpenJTalk
	}
}

func BuildProviderSelectOptions(current string, emojis *appemoji.Registry) []discord.StringSelectMenuOption {
	return []discord.StringSelectMenuOption{
		discord.NewStringSelectMenuOption("Open JTalk", speech.ProviderOpenJTalk).
			WithDescription("超軽量・10 声種（既定）").
			WithEmoji(emojis.ComponentEmoji(appemoji.EmojiTTSOpenJTalk, "🌊")).
			WithDefault(current == speech.ProviderOpenJTalk),
		discord.NewStringSelectMenuOption("Chibi-TTS", speech.ProviderChibi).
			WithDescription("軽量ニューラル・ミオ / ヤマト").
			WithEmoji(emojis.ComponentEmoji(appemoji.EmojiTTSChibi, "✨")).
			WithDefault(current == speech.ProviderChibi),
		discord.NewStringSelectMenuOption("VOICEVOX", speech.ProviderVoicevox).
			WithDescription("多話者・高表現力（オンデマンド起動）").
			WithEmoji(emojis.ComponentEmoji(appemoji.EmojiTTSVoicevox, "🗣️")).
			WithDefault(current == speech.ProviderVoicevox),
	}
}

func ProviderBadge(provider string, emojis *appemoji.Registry) string {
	switch provider {
	case speech.ProviderVoicevox:
		return emojis.Markdown(appemoji.EmojiTTSVoicevox, "🗣️") + " VOICEVOX"
	case speech.ProviderChibi:
		return emojis.Markdown(appemoji.EmojiTTSChibi, "✨") + " Chibi-TTS"
	default:
		return emojis.Markdown(appemoji.EmojiTTSOpenJTalk, "🌊") + " Open JTalk"
	}
}

func FormatBoolOnOff(v bool) string {
	if v {
		return "オン"
	}
	return "オフ"
}

func FormatMemberDictLabel(allow bool) string {
	if allow {
		return "許可（通常単語のみ）"
	}
	return "管理者のみ"
}

func FormatVoiceSourceLabel(source string) string {
	switch source {
	case "guild_override":
		return "このサーバー限定設定"
	case "global_pref":
		return "全サーバー共通設定"
	case "guild_auto_assigned":
		return "自動割り当て（固定）"
	case "guild_auto_pending":
		return "自動割り当て（初回発話時に決定）"
	case "guild_default_auto":
		return "サーバー既定（自動振り分け）"
	default:
		return "サーバー既定"
	}
}

func NormalizeTelemetryWindow(w string) string {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case TelemetryWindow24h:
		return TelemetryWindow24h
	case TelemetryWindow7d:
		return TelemetryWindow7d
	default:
		return TelemetryWindowCurrent
	}
}

func TelemetryWindowLabel(w string) string {
	switch NormalizeTelemetryWindow(w) {
	case TelemetryWindow24h:
		return "過去24時間"
	case TelemetryWindow7d:
		return "過去7日間"
	default:
		return "現在ウィンドウ"
	}
}

// BuildVoicevoxSpeakerSelectOptions returns up to 25 speaker options, keeping currentSpeaker visible.
func BuildVoicevoxSpeakerSelectOptions(groups []speech.SpeakerGroup, currentStyle *speech.Style) (opts []discord.StringSelectMenuOption, currentSpeaker string, totalSpeakers int) {
	totalSpeakers = len(groups)
	if currentStyle != nil {
		currentSpeaker = currentStyle.SpeakerName
		if currentSpeaker == "" {
			currentSpeaker = currentStyle.DisplayName()
		}
	}
	if totalSpeakers == 0 {
		return nil, currentSpeaker, 0
	}

	selected := CapOptionsWithCurrent(groups, 25, func(g speech.SpeakerGroup) bool {
		return currentSpeaker != "" && g.SpeakerName == currentSpeaker
	})
	if currentSpeaker == "" && len(selected) > 0 {
		currentSpeaker = selected[0].SpeakerName
	}

	opts = make([]discord.StringSelectMenuOption, 0, len(selected))
	for _, g := range selected {
		pref := g.PreferredStyle()
		opts = append(opts, discord.NewStringSelectMenuOption(ClampChoiceName(g.SpeakerName), strconv.Itoa(pref.ID)).
			WithDescription(fmt.Sprintf("%d スタイル", len(g.Styles))).
			WithDefault(g.SpeakerName == currentSpeaker))
	}
	return opts, currentSpeaker, totalSpeakers
}

// BuildVoicevoxStyleSelectOptions returns up to 25 style options for a speaker, keeping currentStyleID visible.
func BuildVoicevoxStyleSelectOptions(styles []speech.Style, currentStyle *speech.Style, currentStyleID int) []discord.StringSelectMenuOption {
	if len(styles) == 0 {
		if currentStyle != nil {
			styles = []speech.Style{*currentStyle}
		} else {
			return nil
		}
	}
	selected := CapOptionsWithCurrent(styles, 25, func(st speech.Style) bool {
		return st.ID == currentStyleID
	})
	opts := make([]discord.StringSelectMenuOption, 0, len(selected))
	for _, st := range selected {
		name := st.StyleName
		if name == "" {
			name = st.DisplayName()
		}
		opts = append(opts, discord.NewStringSelectMenuOption(ClampChoiceName(name), strconv.Itoa(st.ID)).
			WithDescription(fmt.Sprintf("スタイル ID: %d", st.ID)).
			WithDefault(st.ID == currentStyleID))
	}
	return opts
}

// BuildVoiceSelectOptions builds select menu options for Open JTalk or Chibi-TTS voices.
func BuildVoiceSelectOptions(provider, currentVoiceID string) []discord.StringSelectMenuOption {
	if provider == speech.ProviderChibi {
		voices := speech.ChibiVoices()
		opts := make([]discord.StringSelectMenuOption, 0, len(voices))
		for _, v := range voices {
			opts = append(opts, discord.NewStringSelectMenuOption(ClampChoiceName(v.Name), v.ID).WithDefault(v.ID == currentVoiceID))
		}
		return opts
	}
	voices := speech.OpenJTalkVoices()
	opts := make([]discord.StringSelectMenuOption, 0, len(voices))
	for _, v := range voices {
		opts = append(opts, discord.NewStringSelectMenuOption(ClampChoiceName(v.Name), v.ID).WithDefault(v.ID == currentVoiceID))
	}
	return opts
}
