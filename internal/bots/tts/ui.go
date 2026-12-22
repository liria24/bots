package tts

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const (
	ttsAccentColor      = 0x22C55E
	ttsMutedAccentColor = 0x64748B
	telemetryAccentClr  = 0x3B82F6
	dictPageSize        = 8

	telemetryWindowCurrent = "current"
	telemetryWindow24h     = "24h"
	telemetryWindow7d      = "7d"

	customIDJoinSkip         = "tts:join:skip"
	customIDJoinSkipAll      = "tts:join:skip_all"
	customIDJoinLeave        = "tts:join:leave"
	customIDJoinOpenVoice    = "tts:join:open_voice"
	customIDJoinOpenDict     = "tts:join:open_dict"
	customIDJoinOpenSettings = "tts:join:open_settings"
	customIDJoinOpenHelp     = "tts:join:open_help"

	customIDVoiceSelect         = "tts:voice:select"
	customIDVoiceSelectSpeaker  = "tts:voice:select_speaker"
	customIDVoiceSelectProvider = "tts:voice:select_provider"
	customIDVoiceEdit           = "tts:voice:edit"
	customIDVoiceReroll         = "tts:voice:reroll"
	customIDVoiceToggleProvider = "tts:voice:toggle_provider"
	customIDVoiceResetGuild     = "tts:voice:reset:guild"
	customIDVoiceResetGlobal    = "tts:voice:reset:global"
	customIDVoiceResetAll       = "tts:voice:reset:all"

	customIDDictPagePrefix    = "tts:dict:page:"
	customIDDictAddPrefix     = "tts:dict:add:"
	customIDDictRemovePrefix  = "tts:dict:remove:"
	customIDDictRefreshPrefix = "tts:dict:refresh:"

	customIDSettingsSelectVoice    = "tts:settings:select_voice"
	customIDSettingsSelectSpeaker  = "tts:settings:select_speaker"
	customIDSettingsSelectProvider = "tts:settings:select_provider"
	customIDSettingsEdit           = "tts:settings:edit"
	customIDSettingsToggleProvider = "tts:settings:toggle_provider"
	customIDSettingsOpenProfile    = "tts:settings:open_profile"

	customIDTelemetryWindowCurrent = "tts:telemetry:win:current"
	customIDTelemetryWindow24h     = "tts:telemetry:win:24h"
	customIDTelemetryWindow7d      = "tts:telemetry:win:7d"
	customIDTelemetryRefreshPrefix = "tts:telemetry:refresh:"

	customIDModalVoiceEdit        = "tts:modal:voice_edit"
	customIDModalSettingsEdit     = "tts:modal:settings_edit"
	customIDModalDictAddPrefix    = "tts:modal:dict_add:"
	customIDModalDictRemovePrefix = "tts:modal:dict_remove:"
)

func formatProviderName(provider string) string {
	switch provider {
	case speech.ProviderVoicevox:
		return "VOICEVOX"
	case speech.ProviderChibi:
		return "Chibi-TTS"
	default:
		return "Open JTalk"
	}
}

func nextProvider(cur string) string {
	switch cur {
	case speech.ProviderOpenJTalk:
		return speech.ProviderChibi
	case speech.ProviderChibi:
		return speech.ProviderVoicevox
	default:
		return speech.ProviderOpenJTalk
	}
}

func buildProviderSelectOptions(current string, emojis *appemoji.Registry) []discord.StringSelectMenuOption {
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

func providerBadge(provider string, emojis *appemoji.Registry) string {
	switch provider {
	case speech.ProviderVoicevox:
		return emojis.Markdown(appemoji.EmojiTTSVoicevox, "🗣️") + " VOICEVOX"
	case speech.ProviderChibi:
		return emojis.Markdown(appemoji.EmojiTTSChibi, "✨") + " Chibi-TTS"
	default:
		return emojis.Markdown(appemoji.EmojiTTSOpenJTalk, "🌊") + " Open JTalk"
	}
}

func formatBoolOnOff(v bool) string {
	if v {
		return "オン"
	}
	return "オフ"
}

func formatMemberDictLabel(allow bool) string {
	if allow {
		return "許可（通常単語のみ）"
	}
	return "管理者のみ"
}

func formatVoiceSourceLabel(source string) string {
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

func normalizeTelemetryWindow(w string) string {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case telemetryWindow24h:
		return telemetryWindow24h
	case telemetryWindow7d:
		return telemetryWindow7d
	default:
		return telemetryWindowCurrent
	}
}

func telemetryWindowLabel(w string) string {
	switch normalizeTelemetryWindow(w) {
	case telemetryWindow24h:
		return "過去24時間"
	case telemetryWindow7d:
		return "過去7日間"
	default:
		return "現在ウィンドウ"
	}
}

func botAvatarURL(client *bot.Client) string {
	if client == nil {
		return ""
	}
	if self, ok := client.Caches.SelfUser(); ok {
		return self.EffectiveAvatarURL()
	}
	return ""
}

// headerBlock builds a Section with a Small Thumbnail when avatarURL is non-empty,
// or returns the text blocks directly to avoid invalid Accessory-less Sections.
func headerBlock(avatarURL string, texts ...discord.TextDisplayComponent) []discord.ContainerSubComponent {
	if avatarURL == "" {
		out := make([]discord.ContainerSubComponent, 0, len(texts))
		for _, t := range texts {
			out = append(out, t)
		}
		return out
	}
	sub := make([]discord.SectionSubComponent, 0, len(texts))
	for _, t := range texts {
		sub = append(sub, t)
	}
	return []discord.ContainerSubComponent{
		discord.NewSection(sub...).WithAccessory(
			discord.NewThumbnail(avatarURL).WithSize(discord.ThumbnailSizeSmall),
		),
	}
}

func buildHelpComponents(avatarURL string, isOwner bool) []discord.LayoutComponent {
	collapsibleItems := []discord.CollapsibleItem{
		discord.NewCollapsibleItem(
			"基本操作",
			discord.NewTextDisplay(
				"`/join [text_channel]` 参加中の VC へ接続してチャットを読み上げ\n"+
					"`/leave` ボイスチャンネルから切断\n"+
					"`/skip [all]` 現在再生中の 1 件をスキップ（`all` で待機キューも全消去）",
			),
		).WithExpanded(true),
		discord.NewCollapsibleItem(
			"自分のボイス設定",
			discord.NewTextDisplay(
				"`/voice` 自分の声設定カードを表示してボタンやメニューから編集\n"+
					"`/voice [voice] [speed]` 全エンジン横断で声や速度をその場ですぐ変更\n"+
					"※ 声の高さ・声質・適用範囲（このサーバー限定／全サーバー共通）・リセットはカードから調整できます。",
			),
		),
		discord.NewCollapsibleItem(
			"読み替え辞書・サーバー設定",
			discord.NewTextDisplay(
				"`/dict list` 読み替え辞書の一覧を表示（画面から追加・削除も可能）\n"+
					"`/dict add <word> <reading>` 単語の読み方を登録・更新\n"+
					"`/dict remove <word>` 登録済みの単語を検索して削除\n"+
					"`/settings` サーバーの既定設定を確認・変更（サーバー管理権限が必要）\n"+
					"`/profile` このサーバー専用の名前・アイコン・バナー・自己紹介を設定",
			),
		),
		discord.NewCollapsibleItem(
			"読み上げルール",
			discord.NewTextDisplay(
				"• 先頭に `;` または `；` を付けたメッセージは読み上げません\n"+
					"• URL やコードブロックは省略して読み上げます\n"+
					"• スポイラー（伏せ字）は「伏せ字」と読み上げます\n"+
					"• 長すぎるメッセージは一定の長さで「以下省略」となります\n"+
					"• VC に参加者がいなくなると自動で切断します",
			),
		),
		discord.NewCollapsibleItem(
			"OSS ライセンス・クレジット表記",
			discord.NewTextDisplay(
				"• **Open JTalk / hts_engine / NAIST-jdic / nitech_jp_atr503_m001**: Nagoya Institute of Technology & Nara Institute of Science and Technology (Modified BSD License)\n"+
					"• **HTS Voice \"Mei\" & \"Takumi\"**: Copyright (c) 2009-2018 MMDAgent Project Team, Nagoya Institute of Technology — **CC BY 3.0** (https://creativecommons.org/licenses/by/3.0/)\n"+
					"• **Chibi-TTS / Chibi-Yomi**: Simulacra Inc. — **Apache-2.0** (https://github.com/simulacra-inc/chibi-runtime)\n"+
					"• **VOICEVOX**: 各キャラクターの利用規約に基づき、必要に応じてクレジット表記（例: `VOICEVOX:ずんだもん`）をご利用ください。詳細なライセンス通知はリポジトリの `THIRD_PARTY_NOTICES.md` を参照してください。",
			),
		),
	}
	if isOwner {
		collapsibleItems = append(collapsibleItems, discord.NewCollapsibleItem(
			"オーナー管理コマンド",
			discord.NewTextDisplay(
				"`/telemetry [window]` 稼働状態・メモリ使用量・期間別集計を確認",
			),
		))
	}

	items := make([]discord.ContainerSubComponent, 0, 4)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("## 🗣️ TTS 読み上げ Bot ヘルプ"),
		discord.NewTextDisplay("Open JTalk・Chibi-TTS・VOICEVOX の 3 つのエンジンに対応した、Discord ボイスチャンネル読み上げ Bot です。"),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewCollapsible(collapsibleItems...),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func buildHelpMessage(avatarURL string, isOwner bool) discord.MessageCreate {
	return discord.NewMessageCreateV2(buildHelpComponents(avatarURL, isOwner)...).WithEphemeral(true)
}

func buildJoinPanelComponents(vcID, textChID snowflake.ID, cfg store.TTSGuildSettings, avatarURL string) []discord.LayoutComponent {
	vcOnlyNote := ""
	if cfg.ReadVCMembersOnly {
		vcOnlyNote = "（VC 参加者のみ）"
	}
	items := make([]discord.ContainerSubComponent, 0, 5)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("### 🔊 ボイスチャンネルへ接続しました"),
		discord.NewTextDisplay(fmt.Sprintf(
			"接続先 VC: <#%s>\n読み上げ対象: <#%s>%s\nサーバー音量: `%d%%` / 既定速度: `%.2fx`",
			vcID.String(), textChID.String(), vcOnlyNote, cfg.VolumePercent, cfg.SpeedScale,
		)),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			discord.NewPrimaryButton("自分の声", customIDJoinOpenVoice).WithEmoji(discord.NewComponentEmoji("🎙️")),
			discord.NewSecondaryButton("スキップ", customIDJoinSkip).WithEmoji(discord.NewComponentEmoji("⏭️")),
			discord.NewDangerButton("切断", customIDJoinLeave).WithEmoji(discord.NewComponentEmoji("👋")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("キューをすべてスキップ", customIDJoinSkipAll).
						WithEmoji(discord.NewComponentEmoji("⏩")).
						WithDescription("再生中と待機中の読み上げを全消去"),
				).WithLabel("再生操作"),
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("読み替え辞書", customIDJoinOpenDict).
						WithEmoji(discord.NewComponentEmoji("📖")).
						WithDescription("単語・正規表現の読み替え一覧"),
					discord.NewDefaultMenuActionItem("サーバー既定設定", customIDJoinOpenSettings).
						WithEmoji(discord.NewComponentEmoji("⚙️")).
						WithDescription("既定エンジン・音量・併読設定"),
				).WithLabel("サーバー設定"),
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("ヘルプ", customIDJoinOpenHelp).
						WithEmoji(discord.NewComponentEmoji("❓")).
						WithDescription("使い方・コマンド一覧・ライセンス"),
				).WithLabel("その他"),
			),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func buildDisconnectedPanelComponents(avatarURL string) []discord.LayoutComponent {
	items := headerBlock(
		avatarURL,
		discord.NewTextDisplay("### 👋 ボイスチャンネルから切断しました"),
		discord.NewTextDisplay("再度読み上げを始める場合は `/join` を実行してください。"),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsMutedAccentColor),
	}
}

func (b *Bot) buildVoicevoxSpeakerSelectOptions(currentStyleID int) (opts []discord.StringSelectMenuOption, currentSpeaker string, totalSpeakers int) {
	groups := b.catalog.Speakers()
	totalSpeakers = len(groups)
	if st, ok := b.catalog.Lookup(currentStyleID); ok {
		currentSpeaker = st.SpeakerName
		if currentSpeaker == "" {
			currentSpeaker = st.DisplayName()
		}
	}
	if totalSpeakers == 0 {
		return nil, currentSpeaker, 0
	}

	const maxOpts = 25
	selected := make([]speech.SpeakerGroup, 0, min(totalSpeakers, maxOpts))
	foundCurrent := false
	for _, g := range groups {
		isCur := g.SpeakerName == currentSpeaker
		if isCur {
			foundCurrent = true
		}
		if len(selected) < maxOpts {
			selected = append(selected, g)
		}
	}
	if !foundCurrent && currentSpeaker != "" {
		for _, g := range groups {
			if g.SpeakerName == currentSpeaker {
				if len(selected) == maxOpts {
					selected = append([]speech.SpeakerGroup{g}, selected[:maxOpts-1]...)
				} else {
					selected = append([]speech.SpeakerGroup{g}, selected...)
				}
				break
			}
		}
	}
	if currentSpeaker == "" && len(selected) > 0 {
		currentSpeaker = selected[0].SpeakerName
	}

	opts = make([]discord.StringSelectMenuOption, 0, len(selected))
	for _, g := range selected {
		pref := g.PreferredStyle()
		opts = append(opts, discord.NewStringSelectMenuOption(clampChoiceName(g.SpeakerName), strconv.Itoa(pref.ID)).
			WithDescription(fmt.Sprintf("%d スタイル", len(g.Styles))).
			WithDefault(g.SpeakerName == currentSpeaker))
	}
	return opts, currentSpeaker, totalSpeakers
}

func (b *Bot) buildVoicevoxStyleSelectOptions(speakerName string, currentStyleID int) []discord.StringSelectMenuOption {
	var styles []speech.Style
	if speakerName != "" {
		styles = b.catalog.StylesForSpeaker(speakerName)
	}
	if len(styles) == 0 {
		if cur, ok := b.catalog.Lookup(currentStyleID); ok {
			styles = []speech.Style{cur}
		} else {
			return nil
		}
	}

	const maxOpts = 25
	selected := styles
	if len(selected) > maxOpts {
		trimmed := make([]speech.Style, 0, maxOpts)
		found := false
		for _, st := range styles {
			if st.ID == currentStyleID {
				found = true
			}
			if len(trimmed) < maxOpts {
				trimmed = append(trimmed, st)
			}
		}
		if !found {
			for _, st := range styles {
				if st.ID == currentStyleID {
					trimmed = append([]speech.Style{st}, trimmed[:maxOpts-1]...)
					break
				}
			}
		}
		selected = trimmed
	}

	opts := make([]discord.StringSelectMenuOption, 0, len(selected))
	for _, st := range selected {
		name := st.StyleName
		if name == "" {
			name = st.DisplayName()
		}
		opts = append(opts, discord.NewStringSelectMenuOption(clampChoiceName(name), strconv.Itoa(st.ID)).
			WithDescription(fmt.Sprintf("スタイル ID: %d", st.ID)).
			WithDefault(st.ID == currentStyleID))
	}
	return opts
}

func (b *Bot) buildVoiceSelectOptions(provider, currentVoiceID string, currentStyleID int) []discord.StringSelectMenuOption {
	if provider == speech.ProviderChibi {
		voices := speech.ChibiVoices()
		opts := make([]discord.StringSelectMenuOption, 0, len(voices))
		for _, v := range voices {
			opts = append(opts, discord.NewStringSelectMenuOption(clampChoiceName(v.Name), v.ID).WithDefault(v.ID == currentVoiceID))
		}
		return opts
	}
	if provider == speech.ProviderVoicevox {
		_, speakerName, _ := b.buildVoicevoxSpeakerSelectOptions(currentStyleID)
		return b.buildVoicevoxStyleSelectOptions(speakerName, currentStyleID)
	}

	voices := speech.OpenJTalkVoices()
	opts := make([]discord.StringSelectMenuOption, 0, len(voices))
	for _, v := range voices {
		opts = append(opts, discord.NewStringSelectMenuOption(clampChoiceName(v.Name), v.ID).WithDefault(v.ID == currentVoiceID))
	}
	return opts
}

func (b *Bot) buildVoiceCardForRequest(req speech.SynthesisRequest, guildCfg store.TTSGuildSettings, source, userAvatar, notice string) []discord.LayoutComponent {
	label := b.formatVoiceLabel(req.Provider, req.VoiceID, req.StyleID)
	if req.Provider == speech.ProviderVoicevox {
		speakerOpts, speakerName, totalSpeakers := b.buildVoicevoxSpeakerSelectOptions(req.StyleID)
		styleOpts := b.buildVoicevoxStyleSelectOptions(speakerName, req.StyleID)
		return buildVoiceCardComponentsWithEmojis(req, guildCfg, source, label, userAvatar, notice, styleOpts, speakerOpts, totalSpeakers, b.emojis)
	}
	opts := b.buildVoiceSelectOptions(req.Provider, req.VoiceID, req.StyleID)
	return buildVoiceCardComponentsWithEmojis(req, guildCfg, source, label, userAvatar, notice, opts, nil, 0, b.emojis)
}

func buildVoiceCardComponents(
	req speech.SynthesisRequest,
	guildCfg store.TTSGuildSettings,
	source string,
	voiceLabel string,
	userAvatarURL string,
	notice string,
	voiceOptions []discord.StringSelectMenuOption,
	speakerOptions []discord.StringSelectMenuOption,
	totalSpeakers int,
) []discord.LayoutComponent {
	return buildVoiceCardComponentsWithEmojis(req, guildCfg, source, voiceLabel, userAvatarURL, notice, voiceOptions, speakerOptions, totalSpeakers, nil)
}

func buildVoiceCardComponentsWithEmojis(
	req speech.SynthesisRequest,
	guildCfg store.TTSGuildSettings,
	source string,
	voiceLabel string,
	userAvatarURL string,
	notice string,
	voiceOptions []discord.StringSelectMenuOption,
	speakerOptions []discord.StringSelectMenuOption,
	totalSpeakers int,
	emojis *appemoji.Registry,
) []discord.LayoutComponent {
	summary := strings.Builder{}
	if notice != "" {
		summary.WriteString(notice)
		summary.WriteString("\n\n")
	}
	voiceDisplay := voiceLabel
	if source == "guild_auto_assigned" {
		voiceDisplay += "（自動割り当て）"
	}
	fmt.Fprintf(&summary,
		"適用元: **%s**\nエンジン: %s\n声: **%s**\n速度: `%.2fx` / サーバー音量: `%d%%`",
		formatVoiceSourceLabel(source),
		providerBadge(req.Provider, emojis),
		voiceDisplay,
		req.SpeedScale,
		guildCfg.VolumePercent,
	)

	normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
	detail := strings.Builder{}
	fmt.Fprintf(&detail, "声の高さ（共通スケール -5.0〜+5.0）: `%+.1f`\n", normPitch)
	if req.Provider == speech.ProviderOpenJTalk {
		alphaText := "既定"
		if req.AlphaScale != nil {
			alphaText = fmt.Sprintf("%.3f", *req.AlphaScale)
		}
		fmt.Fprintf(&detail, "声質・声の太さ: `%s`\n", alphaText)
	}
	detail.WriteString("適用順位: 手動設定（このサーバー ＞ 全サーバー） ＞ 自動割り当て ＞ サーバー既定")

	toggleLabel := formatProviderName(nextProvider(req.Provider)) + " に切替"

	items := make([]discord.ContainerSubComponent, 0, 10)
	items = append(items, headerBlock(
		userAvatarURL,
		discord.NewTextDisplay("### 🎙️ 自分のボイス設定"),
		discord.NewTextDisplay(summary.String()),
	)...)
	items = append(items,
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"詳細パラメータ・設定の優先順位",
				discord.NewTextDisplay(detail.String()),
			),
		),
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			discord.NewStringSelectMenu(customIDVoiceSelectProvider, "エンジンを選択...", buildProviderSelectOptions(req.Provider, emojis)...),
		),
	)
	if req.Provider == speech.ProviderVoicevox && len(speakerOptions) > 0 {
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(customIDVoiceSelectSpeaker, "キャラクターを選択...", speakerOptions...),
		))
	}
	if len(voiceOptions) > 0 {
		placeholder := "声をクイック変更..."
		if req.Provider == speech.ProviderVoicevox {
			placeholder = "スタイルを選択..."
		}
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(customIDVoiceSelect, placeholder, voiceOptions...),
		))
	}
	if req.Provider == speech.ProviderVoicevox && totalSpeakers > 25 {
		items = append(items, discord.NewTextDisplay("-# 26 キャラクター以上は `/voice voice:` で検索できます。"))
	}
	items = append(items, discord.NewActionRow(
		discord.NewPrimaryButton("詳細設定を編集", customIDVoiceEdit).WithEmoji(discord.NewComponentEmoji("🎛️")),
		discord.NewSecondaryButton("ランダムに引き直す", customIDVoiceReroll).WithEmoji(emojis.ComponentEmoji(appemoji.EmojiTTSDice, "🎲")),
		discord.NewOverflowMenu(
			discord.NewOverflowMenuGroup(
				discord.NewDefaultMenuActionItem(toggleLabel, customIDVoiceToggleProvider).
					WithEmoji(discord.NewComponentEmoji("🔁")).
					WithDescription("次の読み上げエンジンへ切り替え"),
			).WithLabel("エンジン切替"),
			discord.NewOverflowMenuGroup(
				discord.NewDangerMenuActionItem("このサーバー限定をリセット", customIDVoiceResetGuild).
					WithDescription("このサーバーだけの個別設定を削除"),
				discord.NewDangerMenuActionItem("全サーバー共通をリセット", customIDVoiceResetGlobal).
					WithDescription("全サーバー共通の個別設定を削除"),
				discord.NewDangerMenuActionItem("すべてリセット", customIDVoiceResetAll).
					WithDescription("すべての個別設定を削除してサーバー既定へ"),
			).WithLabel("設定のリセット"),
		),
	))

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func buildDictListComponents(entries []store.TTSDictEntry, page int, canManage bool, allowMemberDict bool, notice string) []discord.LayoutComponent {
	totalPages := max(1, (len(entries)+dictPageSize-1)/dictPageSize)
	if page < 0 {
		page = 0
	}
	if page >= totalPages {
		page = totalPages - 1
	}

	header := strings.Builder{}
	header.WriteString("### 📖 読み替え辞書")
	if notice != "" {
		header.WriteString("\n")
		header.WriteString(notice)
	}
	fmt.Fprintf(&header, "\n登録数: `%d / %d 件` • ページ `%d / %d`", len(entries), speech.MaxDictEntriesPerGuild, page+1, totalPages)

	var body string
	if len(entries) == 0 {
		body = "このサーバーの読み替え辞書はまだ登録されていません。"
	} else {
		start := page * dictPageSize
		end := min(len(entries), start+dictPageSize)
		var out strings.Builder
		for _, ent := range entries[start:end] {
			kind := "単語"
			if ent.IsRegex {
				kind = "正規表現"
			}
			fmt.Fprintf(&out, "- `#%d` %s（優先度 %d）: `%s` → `%s`\n", ent.EntryID, kind, ent.Priority, ent.Pattern, ent.Replacement)
		}
		body = strings.TrimRight(out.String(), "\n")
	}

	var rowItems []discord.ActionRowSubComponent
	if totalPages > 1 {
		rowItems = append(rowItems,
			discord.NewSecondaryButton("前へ", fmt.Sprintf("%s%d", customIDDictPagePrefix, page-1)).
				WithEmoji(discord.NewComponentEmoji("◀️")).
				WithDisabled(page == 0),
			discord.NewSecondaryButton("次へ", fmt.Sprintf("%s%d", customIDDictPagePrefix, page+1)).
				WithEmoji(discord.NewComponentEmoji("▶️")).
				WithDisabled(page >= totalPages-1),
		)
	}
	if canManage {
		rowItems = append(rowItems,
			discord.NewPrimaryButton("ルールを追加", fmt.Sprintf("%s%d", customIDDictAddPrefix, page)).WithEmoji(discord.NewComponentEmoji("➕")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDangerMenuActionItem("ルールを削除", fmt.Sprintf("%s%d", customIDDictRemovePrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🗑️")).
						WithDescription("登録済みの単語または ID を削除"),
					discord.NewDefaultMenuActionItem("一覧を更新", fmt.Sprintf("%s%d", customIDDictRefreshPrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🔄")).
						WithDescription("最新の辞書内容を再読み込み"),
				).WithLabel("辞書操作"),
			),
		)
	} else if allowMemberDict {
		rowItems = append(rowItems,
			discord.NewPrimaryButton("単語を追加", fmt.Sprintf("%s%d", customIDDictAddPrefix, page)).WithEmoji(discord.NewComponentEmoji("➕")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDangerMenuActionItem("単語を削除", fmt.Sprintf("%s%d", customIDDictRemovePrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🗑️")).
						WithDescription("通常単語の登録を削除"),
					discord.NewDefaultMenuActionItem("一覧を更新", fmt.Sprintf("%s%d", customIDDictRefreshPrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🔄")).
						WithDescription("最新の辞書内容を再読み込み"),
				).WithLabel("辞書操作"),
			),
		)
	} else {
		rowItems = append(rowItems,
			discord.NewSecondaryButton("一覧を更新", fmt.Sprintf("%s%d", customIDDictRefreshPrefix, page)).
				WithEmoji(discord.NewComponentEmoji("🔄")),
		)
	}

	rulesText := "• 優先度が高い順（同じ場合は登録 ID 順）に適用されます\n• 1 サーバーあたり最大 200 件まで登録できます"
	if allowMemberDict {
		rulesText += "\n• 一般メンバーは通常単語の追加・削除が可能です（正規表現・優先度調整は管理者限定）"
	} else {
		rulesText += "\n• 辞書の追加・削除はサーバー管理権限を持つメンバーのみ利用できます"
	}

	items := []discord.ContainerSubComponent{
		discord.NewTextDisplay(header.String()),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(body),
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"辞書の適用ルール",
				discord.NewTextDisplay(rulesText),
			),
		),
		discord.NewSmallSeparator(),
		discord.NewActionRow(rowItems...),
	}
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func (b *Bot) buildSettingsCardForConfig(cfg store.TTSGuildSettings, avatarURL string, canManage bool, notice string) []discord.LayoutComponent {
	label := b.formatVoiceLabel(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	if cfg.DefaultProvider == speech.ProviderVoicevox {
		speakerOpts, speakerName, totalSpeakers := b.buildVoicevoxSpeakerSelectOptions(cfg.StyleID)
		styleOpts := b.buildVoicevoxStyleSelectOptions(speakerName, cfg.StyleID)
		return buildSettingsCardComponentsWithEmojis(cfg, label, avatarURL, canManage, notice, styleOpts, speakerOpts, totalSpeakers, b.emojis)
	}
	opts := b.buildVoiceSelectOptions(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	return buildSettingsCardComponentsWithEmojis(cfg, label, avatarURL, canManage, notice, opts, nil, 0, b.emojis)
}

func buildSettingsCardComponents(
	cfg store.TTSGuildSettings,
	voiceLabel string,
	avatarURL string,
	canManage bool,
	notice string,
	voiceOptions []discord.StringSelectMenuOption,
	speakerOptions []discord.StringSelectMenuOption,
	totalSpeakers int,
) []discord.LayoutComponent {
	return buildSettingsCardComponentsWithEmojis(cfg, voiceLabel, avatarURL, canManage, notice, voiceOptions, speakerOptions, totalSpeakers, nil)
}

func buildSettingsCardComponentsWithEmojis(
	cfg store.TTSGuildSettings,
	voiceLabel string,
	avatarURL string,
	canManage bool,
	notice string,
	voiceOptions []discord.StringSelectMenuOption,
	speakerOptions []discord.StringSelectMenuOption,
	totalSpeakers int,
	emojis *appemoji.Registry,
) []discord.LayoutComponent {
	summary := strings.Builder{}
	if notice != "" {
		summary.WriteString(notice)
		summary.WriteString("\n\n")
	}
	fmt.Fprintf(&summary,
		"既定エンジン: %s\n既定の声: **%s**\n既定速度: `%.2fx` / サーバー音量: `%d%%`\nランダム自動割り当て: `%s`\nVC 内チャット併読: `%s`\nVC 参加者のみ読み上げ: `%s`\n一般メンバーの辞書編集: `%s`",
		providerBadge(cfg.DefaultProvider, emojis),
		voiceLabel,
		cfg.SpeedScale,
		cfg.VolumePercent,
		formatBoolOnOff(cfg.AutoAssignOpenJTalk),
		formatBoolOnOff(cfg.AutoReadTextInVoice),
		formatBoolOnOff(cfg.ReadVCMembersOnly),
		formatMemberDictLabel(cfg.AllowMemberDict),
	)

	items := make([]discord.ContainerSubComponent, 0, 8)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("### ⚙️ サーバー既定の TTS 設定"),
		discord.NewTextDisplay(summary.String()),
	)...)
	items = append(items, discord.NewSmallSeparator())

	if canManage {
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(customIDSettingsSelectProvider, "既定エンジンを選択...", buildProviderSelectOptions(cfg.DefaultProvider, emojis)...),
		))
		if cfg.DefaultProvider == speech.ProviderVoicevox && len(speakerOptions) > 0 {
			items = append(items, discord.NewActionRow(
				discord.NewStringSelectMenu(customIDSettingsSelectSpeaker, "既定キャラクターを選択...", speakerOptions...),
			))
		}
		if len(voiceOptions) > 0 {
			placeholder := "既定の声をクイック変更..."
			if cfg.DefaultProvider == speech.ProviderVoicevox {
				placeholder = "既定スタイルを選択..."
			}
			items = append(items, discord.NewActionRow(
				discord.NewStringSelectMenu(customIDSettingsSelectVoice, placeholder, voiceOptions...),
			))
		}
		if cfg.DefaultProvider == speech.ProviderVoicevox && totalSpeakers > 25 {
			items = append(items, discord.NewTextDisplay("-# 26 キャラクター以上は `/settings voice:` で検索できます。"))
		}
		toggleLabel := formatProviderName(nextProvider(cfg.DefaultProvider)) + " に切替"
		items = append(items, discord.NewActionRow(
			discord.NewPrimaryButton("設定を編集", customIDSettingsEdit).WithEmoji(discord.NewComponentEmoji("⚙️")),
			discord.NewSecondaryButton(toggleLabel, customIDSettingsToggleProvider).WithEmoji(discord.NewComponentEmoji("🔁")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("サーバー別プロフィール", customIDSettingsOpenProfile).
						WithEmoji(discord.NewComponentEmoji("🪪")).
						WithDescription("このサーバー専用の名前・アイコン・自己紹介"),
				).WithLabel("表示カスタマイズ"),
			),
		))
	} else {
		items = append(items, discord.NewTextDisplay("-# 設定を変更するには「サーバー管理」権限が必要です。"))
	}

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func formatTelemetryWindowBlock(sum speech.TelemetryWindowSummary) string {
	hitPct := sum.CacheHitRate * 100
	return fmt.Sprintf(
		"リクエスト: `%d`（ヒット率 `%.1f%%` / エラー `%d`）\nRTF: `%.3f` / レイテンシ P50 `%dms` ・ P95 `%dms`\nモデル読込: `%d` / 退避: `%d`\nピーク VC: `%d` / ピーク RSS: 本体 `%.1fMB` ・ VV `%.1fMB` ・ OJT `%.1fMB`",
		sum.Requests, hitPct, sum.Errors,
		sum.RTF, sum.P50Ms, sum.P95Ms,
		sum.VVMLoads, sum.VVMEvictions,
		sum.PeakActiveVCs, sum.PeakParentRSSMB, sum.PeakVoicevoxRSSMB, sum.PeakOJTRSSMB,
	)
}

func formatTelemetryProvidersBlock(sum speech.TelemetryWindowSummary) string {
	order := []string{speech.ProviderOpenJTalk, speech.ProviderChibi, speech.ProviderVoicevox}
	var b strings.Builder
	for i, key := range order {
		ps := sum.Providers[key]
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b,
			"• **%s**: `%d` 件 / ヒット `%.1f%%` / RTF `%.3f` / P50 `%dms` ・ P95 `%dms` / エラー `%d`",
			formatProviderName(key), ps.Requests, ps.CacheHitRate*100, ps.RTF, ps.P50Ms, ps.P95Ms, ps.Errors,
		)
	}
	return b.String()
}

func selectTelemetryWindow(snap speech.TelemetryResponse, window string) speech.TelemetryWindowSummary {
	switch normalizeTelemetryWindow(window) {
	case telemetryWindow24h:
		return snap.Last24h
	case telemetryWindow7d:
		return snap.Last7d
	default:
		return snap.CurrentWindow
	}
}

func buildTelemetryCardComponents(snap speech.TelemetryResponse, window string, avatarURL string) []discord.LayoutComponent {
	win := normalizeTelemetryWindow(window)
	winLabel := telemetryWindowLabel(win)
	selected := selectTelemetryWindow(snap, win)

	res := snap.Runtime.Residency
	vvState := "停止中"
	if snap.Runtime.VoicevoxRunning {
		vvState = fmt.Sprintf("稼働中（`%.1fMB` / スロット `%d/%d`）", snap.Runtime.VoicevoxRSSMB, snap.Runtime.VoicevoxLoadedSlot, res.Policy.MaxSlots)
	}
	ojtState := "停止中"
	if snap.Runtime.OJTRunning {
		ojtState = fmt.Sprintf("稼働中（`%.1fMB`）", snap.Runtime.OJTRSSMB)
	}
	budgetNote := ""
	if res.ChildBudgetMB > 0 {
		budgetNote = fmt.Sprintf("（上限目安 `%dMB`）", res.ChildBudgetMB)
	}
	headerSummary := fmt.Sprintf(
		"Tier: `%s` / アクティブ VC: `%d` / 直近5分モデル: `%d` / 単一エンジン排他: `%s`\n本体プロセス: `%.1fMB`%s\nVOICEVOX ワーカー: %s（上限 `%dMB`）\nOpen JTalk ワーカー: %s",
		res.Tier, res.ActiveVCs, res.RecentVVMs, formatBoolOnOff(res.SingleEngineActive),
		snap.Runtime.ParentRSSMB, budgetNote,
		vvState, res.Policy.MaxRSSMB,
		ojtState,
	)

	compareText := fmt.Sprintf(
		"• **現在ウィンドウ**: `%d` 件 / ヒット `%.1f%%` / エラー `%d` / P95 `%dms`\n"+
			"• **過去24時間**: `%d` 件 / ヒット `%.1f%%` / エラー `%d` / P95 `%dms`\n"+
			"• **過去7日間**: `%d` 件 / ヒット `%.1f%%` / エラー `%d` / P95 `%dms`",
		snap.CurrentWindow.Requests, snap.CurrentWindow.CacheHitRate*100, snap.CurrentWindow.Errors, snap.CurrentWindow.P95Ms,
		snap.Last24h.Requests, snap.Last24h.CacheHitRate*100, snap.Last24h.Errors, snap.Last24h.P95Ms,
		snap.Last7d.Requests, snap.Last7d.CacheHitRate*100, snap.Last7d.Errors, snap.Last7d.P95Ms,
	)

	winBtn := func(label, customID string, active bool) discord.ButtonComponent {
		if active {
			return discord.NewPrimaryButton(label, customID)
		}
		return discord.NewSecondaryButton(label, customID)
	}

	items := make([]discord.ContainerSubComponent, 0, 8)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("### 📊 TTS テレメトリ"),
		discord.NewTextDisplay(headerSummary),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(fmt.Sprintf("**%s**\n%s\n-# 更新時刻: %s", winLabel, formatTelemetryWindowBlock(selected), snap.Timestamp)),
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				fmt.Sprintf("エンジン別内訳（%s）", winLabel),
				discord.NewTextDisplay(formatTelemetryProvidersBlock(selected)),
			),
			discord.NewCollapsibleItem(
				"3期間クイック比較（現在 / 24時間 / 7日間）",
				discord.NewTextDisplay(compareText),
			),
		),
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			winBtn("現在", customIDTelemetryWindowCurrent, win == telemetryWindowCurrent),
			winBtn("24時間", customIDTelemetryWindow24h, win == telemetryWindow24h),
			winBtn("7日間", customIDTelemetryWindow7d, win == telemetryWindow7d),
			discord.NewSecondaryButton("更新", customIDTelemetryRefreshPrefix+win).WithEmoji(discord.NewComponentEmoji("🔄")),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(telemetryAccentClr),
	}
}

func buildVoiceEditModal(req speech.SynthesisRequest, currentScope string, voiceOptions []discord.StringSelectMenuOption) discord.ModalCreate {
	speedVal := fmt.Sprintf("%.2f", req.SpeedScale)
	normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
	pitchVal := fmt.Sprintf("%.1f", normPitch)

	comps := []discord.LayoutComponent{
		discord.NewLabel(
			"読み上げエンジン",
			discord.NewRadioGroup(
				"provider",
				discord.NewRadioGroupOption(speech.ProviderOpenJTalk, "Open JTalk").WithDefault(req.Provider == speech.ProviderOpenJTalk || (req.Provider != speech.ProviderChibi && req.Provider != speech.ProviderVoicevox)),
				discord.NewRadioGroupOption(speech.ProviderChibi, "Chibi-TTS").WithDefault(req.Provider == speech.ProviderChibi),
				discord.NewRadioGroupOption(speech.ProviderVoicevox, "VOICEVOX").WithDefault(req.Provider == speech.ProviderVoicevox),
			).WithRequired(true),
		),
	}
	if len(voiceOptions) > 0 {
		opts := voiceOptions
		if len(opts) > 25 {
			opts = opts[:25]
		}
		comps = append(comps, discord.NewLabel(
			"声・スタイル",
			discord.NewStringSelectMenu("voice", "現在の声のまま（変更時のみ選択）", opts...).WithRequired(false),
		).WithDescription("別エンジンへ変更した場合はその既定の声になります"))
	}
	comps = append(comps,
		discord.NewLabel(
			"読み上げ速度",
			discord.NewShortTextInput("speed").WithRequired(true).WithValue(speedVal).WithPlaceholder("例: 1.00"),
		).WithDescription("0.50〜2.00（標準: 1.00）"),
		discord.NewLabel(
			"声の高さ",
			discord.NewShortTextInput("pitch").WithRequired(true).WithValue(pitchVal).WithPlaceholder("例: 0.0"),
		).WithDescription("-5.0〜+5.0（標準: 0.0、低い〜高い）"),
		discord.NewLabel(
			"設定の適用範囲",
			discord.NewRadioGroup(
				"scope",
				discord.NewRadioGroupOption("global", "全サーバー共通").WithDefault(currentScope != "guild"),
				discord.NewRadioGroupOption("guild", "このサーバー限定").WithDefault(currentScope == "guild"),
			).WithRequired(true),
		),
	)

	return discord.NewModalCreate(customIDModalVoiceEdit, "ボイス詳細設定", comps...)
}

func buildSettingsEditModal(cfg store.TTSGuildSettings, voiceOptions []discord.StringSelectMenuOption) discord.ModalCreate {
	comps := []discord.LayoutComponent{
		discord.NewLabel(
			"既定エンジン",
			discord.NewRadioGroup(
				"provider",
				discord.NewRadioGroupOption(speech.ProviderOpenJTalk, "Open JTalk").WithDefault(cfg.DefaultProvider == speech.ProviderOpenJTalk || (cfg.DefaultProvider != speech.ProviderChibi && cfg.DefaultProvider != speech.ProviderVoicevox)),
				discord.NewRadioGroupOption(speech.ProviderChibi, "Chibi-TTS").WithDefault(cfg.DefaultProvider == speech.ProviderChibi),
				discord.NewRadioGroupOption(speech.ProviderVoicevox, "VOICEVOX").WithDefault(cfg.DefaultProvider == speech.ProviderVoicevox),
			).WithRequired(true),
		),
	}
	if len(voiceOptions) > 0 {
		opts := voiceOptions
		if len(opts) > 25 {
			opts = opts[:25]
		}
		comps = append(comps, discord.NewLabel(
			"既定の声・スタイル",
			discord.NewStringSelectMenu("voice", "現在の声のまま（変更時のみ選択）", opts...).WithRequired(false),
		))
	}
	comps = append(comps,
		discord.NewLabel(
			"既定の読み上げ速度",
			discord.NewShortTextInput("speed").WithRequired(true).WithValue(fmt.Sprintf("%.2f", cfg.SpeedScale)).WithPlaceholder("例: 1.00"),
		).WithDescription("0.50〜2.00（標準: 1.00）"),
		discord.NewLabel(
			"サーバー音量",
			discord.NewShortTextInput("volume").WithRequired(true).WithValue(strconv.Itoa(cfg.VolumePercent)).WithPlaceholder("例: 100"),
		).WithDescription("10〜200%（標準: 100%）"),
		discord.NewLabel(
			"オプション設定",
			discord.NewCheckboxGroup(
				"options",
				discord.NewCheckboxGroupOption("auto_assign", "未設定ユーザーの声をランダム自動割り当て").
					WithDescription("初回発話時に声を抽選して固定（手動設定で上書き可）").
					WithDefault(cfg.AutoAssignOpenJTalk),
				discord.NewCheckboxGroupOption("auto_read_tiv", "VC 内チャットも併読する").
					WithDescription("別チャンネル指定時も VC 内蔵チャットを読み上げ").
					WithDefault(cfg.AutoReadTextInVoice),
				discord.NewCheckboxGroupOption("vc_members_only", "VC 参加者のみ読み上げる").
					WithDescription("接続中 VC にいるメンバーの発言だけを読み上げ").
					WithDefault(cfg.ReadVCMembersOnly),
				discord.NewCheckboxGroupOption("allow_member_dict", "一般メンバーの辞書編集を許可").
					WithDescription("通常単語の追加・削除のみ許可（正規表現は管理者限定）").
					WithDefault(cfg.AllowMemberDict),
			).WithRequired(false),
		),
	)
	return discord.NewModalCreate(customIDModalSettingsEdit, "サーバー既定 TTS 設定", comps...)
}

func buildDictAddModal(page int, allowAdvanced bool) discord.ModalCreate {
	wordLabel := "読み替え前の単語"
	if allowAdvanced {
		wordLabel = "読み替え前の単語（または正規表現）"
	}
	comps := []discord.LayoutComponent{
		discord.NewLabel(
			wordLabel,
			discord.NewShortTextInput("pattern").WithRequired(true).WithMaxLength(speech.MaxDictPatternRunes),
		).WithDescription(fmt.Sprintf("最大 %d 文字", speech.MaxDictPatternRunes)),
		discord.NewLabel(
			"読み方",
			discord.NewShortTextInput("replacement").WithRequired(true).WithMaxLength(speech.MaxDictReplacementRunes),
		).WithDescription(fmt.Sprintf("ひらがな・カタカナ推奨（最大 %d 文字）", speech.MaxDictReplacementRunes)),
	}
	if allowAdvanced {
		comps = append(comps,
			discord.NewLabel(
				"優先度",
				discord.NewShortTextInput("priority").WithRequired(false).WithValue("100").WithPlaceholder("0〜1000"),
			).WithDescription("大きいほど先に適用（0〜1000、既定: 100）"),
			discord.NewLabel(
				"正規表現として扱う",
				discord.NewCheckbox("is_regex").WithDefault(false),
			).WithDescription("チェックすると正規表現パターンとして登録します"),
		)
	}
	title := "単語を辞書に追加"
	if allowAdvanced {
		title = "読み替えルールを追加"
	}
	return discord.NewModalCreate(fmt.Sprintf("%s%d", customIDModalDictAddPrefix, page), title, comps...)
}

func buildDictRemoveModal(page int) discord.ModalCreate {
	return discord.NewModalCreate(
		fmt.Sprintf("%s%d", customIDModalDictRemovePrefix, page),
		"辞書エントリを削除",
		discord.NewLabel(
			"削除する単語または ID",
			discord.NewShortTextInput("target").WithRequired(true).WithPlaceholder("例: 単語名 または #12"),
		).WithDescription("登録済みの単語、または /dict list の #番号"),
	)
}

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(errMsgGuildOnly).WithEphemeral(true))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	switch d := e.Data.(type) {
	case discord.ButtonInteractionData:
		b.handleComponentAction(ctx, e, d.CustomID())
	case discord.MenuActionItemInteractionData:
		b.handleComponentAction(ctx, e, d.CustomID())
	case discord.StringSelectMenuInteractionData:
		if len(d.Values) == 0 {
			return
		}
		b.handleComponentSelect(ctx, e, d.CustomID(), d.Values[0])
	}
}

func (b *Bot) handleComponentAction(ctx context.Context, e *events.ComponentInteractionCreate, customID string) {
	guildID := *e.GuildID()
	guildStr := guildID.String()
	userStr := e.User().ID.String()
	canManage := hasManageGuild(e.Member())

	switch customID {
	case customIDJoinSkip:
		if _, _, connected := b.pipeline.MonitoredChannels(guildID); connected && !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
			b.replyComponentEphemeral(e, errMsgVCControlRequired)
			return
		}
		if !b.pipeline.SkipCurrent(guildID) {
			b.replyComponentEphemeral(e, errMsgNotConnected)
			return
		}
		b.replyComponentEphemeral(e, "⏭️ 現在再生中の読み上げをスキップしました。")

	case customIDJoinSkipAll:
		if _, _, connected := b.pipeline.MonitoredChannels(guildID); connected && !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
			b.replyComponentEphemeral(e, errMsgVCControlRequired)
			return
		}
		if !b.pipeline.Skip(guildID) {
			b.replyComponentEphemeral(e, errMsgNotConnected)
			return
		}
		b.replyComponentEphemeral(e, "⏭️ 現在の読み上げと待機キューをすべてスキップしました。")

	case customIDJoinLeave:
		_, _, connected := b.pipeline.MonitoredChannels(guildID)
		if connected {
			if !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
				b.replyComponentEphemeral(e, errMsgVCControlRequired)
				return
			}
		} else if !canManage {
			b.replyComponentEphemeral(e, errMsgNotConnected)
			return
		}
		if !b.pipeline.Leave(ctx, guildID) {
			if b.store != nil {
				_ = b.store.DeleteTTSActiveSession(ctx, guildStr)
			}
			_ = e.UpdateMessage(discord.NewMessageUpdateV2(buildDisconnectedPanelComponents(botAvatarURL(e.Client()))...))
			return
		}
		if b.store != nil {
			_ = b.store.DeleteTTSActiveSession(ctx, guildStr)
		}
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(buildDisconnectedPanelComponents(botAvatarURL(e.Client()))...))

	case customIDJoinOpenVoice:
		req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load user voice pref from panel", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(b.buildVoiceCardForRequest(req, guildCfg, source, e.User().EffectiveAvatarURL(), "")...).WithEphemeral(true))

	case customIDJoinOpenDict:
		guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for dict panel", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to list dict entries from panel", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericList)
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(buildDictListComponents(entries, 0, canManage, guildCfg.AllowMemberDict, "")...).WithEphemeral(true))

	case customIDJoinOpenSettings:
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings from panel", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), canManage, "")...).WithEphemeral(true))

	case customIDJoinOpenHelp:
		_ = e.CreateMessage(buildHelpMessage(botAvatarURL(e.Client()), b.isOwner(e.User().ID)))

	case customIDVoiceEdit:
		req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load voice pref for modal", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		scope := "global"
		if source == "guild_override" {
			scope = "guild"
		}
		voiceOpts := b.buildVoiceSelectOptions(req.Provider, req.VoiceID, req.StyleID)
		_ = e.Modal(buildVoiceEditModal(req, scope, voiceOpts))

	case customIDVoiceReroll:
		updatedReq, guildCfg, newSource, notice, err := b.rerollUserRandomVoice(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to reroll random voice", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))

	case customIDVoiceToggleProvider:
		req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load voice pref for toggle", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		prefGuildID := ""
		if source == "guild_override" {
			prefGuildID = guildStr
		}
		targetProvider := nextProvider(req.Provider)
		normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
		newPref := store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   targetProvider,
			SpeedScale: req.SpeedScale,
			PitchScale: speech.DenormalizePitchFromScale(targetProvider, normPitch),
			StyleID:    speech.DefaultStyleID,
		}
		switch targetProvider {
		case speech.ProviderOpenJTalk:
			newPref.VoiceID = speech.DefaultOpenJTalkVoiceID
		case speech.ProviderChibi:
			newPref.VoiceID = speech.DefaultChibiVoiceID
		}
		if err := b.store.UpsertTTSUserPref(ctx, newPref); err != nil {
			b.logger.Error("failed to toggle user provider", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateUserPref(newPref.GuildID, userStr)
		updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.replyComponentEphemeral(e, fmt.Sprintf("✅ エンジンを `%s` に切り替えました。", formatProviderName(newPref.Provider)))
			return
		}
		notice := fmt.Sprintf("✅ エンジンを `%s` に切り替えました。", formatProviderName(newPref.Provider))
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))

	case customIDVoiceResetGuild, customIDVoiceResetGlobal, customIDVoiceResetAll:
		scope := "all"
		if customID == customIDVoiceResetGuild {
			scope = "guild"
		} else if customID == customIDVoiceResetGlobal {
			scope = "global"
		}
		notice, err := b.resetUserVoicePref(ctx, guildStr, userStr, scope)
		if err != nil {
			b.logger.Error("failed to reset voice pref from component", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericDelete)
			return
		}
		req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.replyComponentEphemeral(e, notice)
			return
		}
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(req, guildCfg, source, e.User().EffectiveAvatarURL(), notice)...))

	case customIDSettingsEdit:
		if !canManage {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for modal", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		voiceOpts := b.buildVoiceSelectOptions(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
		_ = e.Modal(buildSettingsEditModal(cfg, voiceOpts))

	case customIDSettingsOpenProfile:
		if !canManage {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(
			guildprofile.BuildCard(ttsProfilePrefix, "TTS 読み上げ", botAvatarURL(e.Client()), b.buildAutoBio(), ttsAccentColor, "")...,
		).WithEphemeral(true))

	case guildprofile.CustomIDEdit(ttsProfilePrefix):
		if !canManage {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		_ = e.Modal(guildprofile.BuildEditModal(ttsProfilePrefix))

	case guildprofile.CustomIDAutoBio(ttsProfilePrefix):
		if !canManage {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		if err := e.DeferUpdateMessage(); err != nil {
			return
		}
		bio := b.buildAutoBio()
		notice, err := guildprofile.ApplyUpdate(ctx, e.Client().Rest, guildID, guildprofile.UpdateInput{Bio: &bio})
		if err != nil {
			notice = "⚠️ " + err.Error()
		}
		if _, uErr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(guildprofile.BuildCard(ttsProfilePrefix, "TTS 読み上げ", botAvatarURL(e.Client()), b.buildAutoBio(), ttsAccentColor, notice)...),
		); uErr != nil {
			b.logger.Warn("failed to update tts profile card after auto-bio", slog.Any("err", uErr))
		}

	case guildprofile.CustomIDReset(ttsProfilePrefix):
		if !canManage {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		if err := e.DeferUpdateMessage(); err != nil {
			return
		}
		notice, err := guildprofile.ApplyReset(ctx, e.Client().Rest, guildID)
		if err != nil {
			notice = "⚠️ " + err.Error()
		}
		if _, uErr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(guildprofile.BuildCard(ttsProfilePrefix, "TTS 読み上げ", botAvatarURL(e.Client()), b.buildAutoBio(), ttsAccentColor, notice)...),
		); uErr != nil {
			b.logger.Warn("failed to update tts profile card after reset", slog.Any("err", uErr))
		}

	case customIDSettingsToggleProvider:
		if !canManage {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for toggle", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		cfg.DefaultProvider = nextProvider(cfg.DefaultProvider)
		switch cfg.DefaultProvider {
		case speech.ProviderOpenJTalk:
			if _, ok := speech.LookupOpenJTalkVoice(cfg.DefaultVoiceID); !ok {
				cfg.DefaultVoiceID = speech.DefaultOpenJTalkVoiceID
			}
		case speech.ProviderChibi:
			if _, ok := speech.LookupChibiVoice(cfg.DefaultVoiceID); !ok {
				cfg.DefaultVoiceID = speech.DefaultChibiVoiceID
			}
		case speech.ProviderVoicevox:
			if cfg.StyleID < 0 {
				cfg.StyleID = speech.DefaultStyleID
			}
		}
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to toggle guild provider", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildStr)
		notice := fmt.Sprintf("✅ サーバー既定エンジンを `%s` に切り替えました。", formatProviderName(cfg.DefaultProvider))
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), canManage, notice)...))

	case customIDTelemetryWindowCurrent, customIDTelemetryWindow24h, customIDTelemetryWindow7d:
		win := telemetryWindowCurrent
		if customID == customIDTelemetryWindow24h {
			win = telemetryWindow24h
		} else if customID == customIDTelemetryWindow7d {
			win = telemetryWindow7d
		}
		b.updateTelemetryCard(ctx, e, win)

	default:
		switch {
		case strings.HasPrefix(customID, customIDTelemetryRefreshPrefix):
			win := normalizeTelemetryWindow(strings.TrimPrefix(customID, customIDTelemetryRefreshPrefix))
			b.updateTelemetryCard(ctx, e, win)
		case strings.HasPrefix(customID, customIDDictAddPrefix):
			page, _ := strconv.Atoi(strings.TrimPrefix(customID, customIDDictAddPrefix))
			if !canManage {
				cfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
				if err != nil {
					b.logger.Error("failed to load guild settings for dict add", slog.String("guild_id", guildStr), slog.Any("err", err))
					b.replyComponentEphemeral(e, errMsgGenericLoad)
					return
				}
				if !cfg.AllowMemberDict {
					b.replyComponentEphemeral(e, errMsgDictPerm)
					return
				}
			}
			_ = e.Modal(buildDictAddModal(page, canManage))
		case strings.HasPrefix(customID, customIDDictRemovePrefix):
			page, _ := strconv.Atoi(strings.TrimPrefix(customID, customIDDictRemovePrefix))
			if !canManage {
				cfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
				if err != nil {
					b.logger.Error("failed to load guild settings for dict remove", slog.String("guild_id", guildStr), slog.Any("err", err))
					b.replyComponentEphemeral(e, errMsgGenericLoad)
					return
				}
				if !cfg.AllowMemberDict {
					b.replyComponentEphemeral(e, errMsgDictPerm)
					return
				}
			}
			_ = e.Modal(buildDictRemoveModal(page))
		case strings.HasPrefix(customID, customIDDictPagePrefix):
			page, err := strconv.Atoi(strings.TrimPrefix(customID, customIDDictPagePrefix))
			if err != nil {
				page = 0
			}
			b.updateDictListPage(ctx, e, guildStr, page, canManage, "")
		case strings.HasPrefix(customID, customIDDictRefreshPrefix):
			page, err := strconv.Atoi(strings.TrimPrefix(customID, customIDDictRefreshPrefix))
			if err != nil {
				page = 0
			}
			b.updateDictListPage(ctx, e, guildStr, page, canManage, "🔄 一覧を更新しました。")
		}
	}
}

func (b *Bot) updateTelemetryCard(ctx context.Context, e *events.ComponentInteractionCreate, window string) {
	if !b.isOwner(e.User().ID) {
		b.replyComponentEphemeral(e, errMsgOwnerOnly)
		return
	}
	if b.cfg.OwnerGuildID != 0 && *e.GuildID() != b.cfg.OwnerGuildID {
		b.replyComponentEphemeral(e, errMsgOwnerGuildOnly)
		return
	}
	if err := e.DeferUpdateMessage(); err != nil {
		return
	}
	snap, err := b.SampleAndTelemetrySnapshot(ctx)
	if err != nil {
		b.logger.Error("failed to refresh telemetry snapshot", slog.Any("err", err))
		_, _ = e.Client().Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent(errMsgGenericTelemetry).WithEphemeral(true))
		return
	}
	if _, uErr := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(buildTelemetryCardComponents(snap, window, botAvatarURL(e.Client()))...),
	); uErr != nil {
		b.logger.Warn("failed to update telemetry card", slog.Any("err", uErr))
	}
}

func (b *Bot) updateDictListPage(ctx context.Context, e *events.ComponentInteractionCreate, guildStr string, page int, canManage bool, notice string) {
	guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings for dict page", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to list dict entries", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericList)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(buildDictListComponents(entries, page, canManage, guildCfg.AllowMemberDict, notice)...))
}

func (b *Bot) handleComponentSelect(ctx context.Context, e *events.ComponentInteractionCreate, customID, value string) {
	guildID := *e.GuildID()
	guildStr := guildID.String()
	userStr := e.User().ID.String()

	switch customID {
	case customIDVoiceSelectProvider:
		if !isValidProvider(value) {
			b.replyComponentEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
			return
		}
		req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load voice pref for provider select", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		prefGuildID := ""
		if source == "guild_override" {
			prefGuildID = guildStr
		}
		normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
		newPref := store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   value,
			SpeedScale: req.SpeedScale,
			PitchScale: speech.DenormalizePitchFromScale(value, normPitch),
			StyleID:    speech.DefaultStyleID,
		}
		switch value {
		case speech.ProviderOpenJTalk:
			newPref.VoiceID = speech.DefaultOpenJTalkVoiceID
		case speech.ProviderChibi:
			newPref.VoiceID = speech.DefaultChibiVoiceID
		}
		if err := b.store.UpsertTTSUserPref(ctx, newPref); err != nil {
			b.logger.Error("failed to switch user provider", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateUserPref(newPref.GuildID, userStr)
		updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.replyComponentEphemeral(e, fmt.Sprintf("✅ エンジンを `%s` に切り替えました。", formatProviderName(newPref.Provider)))
			return
		}
		notice := fmt.Sprintf("✅ エンジンを `%s` に切り替えました。", formatProviderName(newPref.Provider))
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))

	case customIDVoiceSelect, customIDVoiceSelectSpeaker:
		req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load voice pref for select", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		targetProvider := req.Provider
		if customID == customIDVoiceSelectSpeaker {
			targetProvider = speech.ProviderVoicevox
		}
		voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(targetProvider, value)
		if err != nil {
			b.replyComponentEphemeral(e, "⚠️ "+err.Error())
			return
		}
		prefGuildID := ""
		if source == "guild_override" {
			prefGuildID = guildStr
		}
		pitch := req.PitchScale
		alpha := req.AlphaScale
		if targetProvider != req.Provider {
			normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
			pitch = speech.DenormalizePitchFromScale(targetProvider, normPitch)
			if targetProvider != speech.ProviderOpenJTalk {
				alpha = nil
			}
		}
		if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   targetProvider,
			VoiceID:    voiceID,
			StyleID:    styleID,
			SpeedScale: req.SpeedScale,
			PitchScale: pitch,
			AlphaScale: alpha,
		}); err != nil {
			b.logger.Error("failed to save voice pref from select", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateUserPref(prefGuildID, userStr)
		updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.replyComponentEphemeral(e, fmt.Sprintf("✅ 声を **%s** に変更しました。", voiceLabel))
			return
		}
		notice := fmt.Sprintf("✅ 声を **%s** に変更しました。", voiceLabel)
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))

	case customIDSettingsSelectProvider:
		if !hasManageGuild(e.Member()) {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		if !isValidProvider(value) {
			b.replyComponentEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for provider select", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		cfg.DefaultProvider = value
		switch value {
		case speech.ProviderOpenJTalk:
			if _, ok := speech.LookupOpenJTalkVoice(cfg.DefaultVoiceID); !ok {
				cfg.DefaultVoiceID = speech.DefaultOpenJTalkVoiceID
			}
		case speech.ProviderChibi:
			if _, ok := speech.LookupChibiVoice(cfg.DefaultVoiceID); !ok {
				cfg.DefaultVoiceID = speech.DefaultChibiVoiceID
			}
		case speech.ProviderVoicevox:
			if cfg.StyleID < 0 {
				cfg.StyleID = speech.DefaultStyleID
			}
		}
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to switch guild provider", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildStr)
		notice := fmt.Sprintf("✅ サーバー既定エンジンを `%s` に切り替えました。", formatProviderName(cfg.DefaultProvider))
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, notice)...))

	case customIDSettingsSelectVoice, customIDSettingsSelectSpeaker:
		if !hasManageGuild(e.Member()) {
			b.replyComponentEphemeral(e, errMsgManageRequired)
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for select", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		targetProvider := cfg.DefaultProvider
		if customID == customIDSettingsSelectSpeaker {
			targetProvider = speech.ProviderVoicevox
			cfg.DefaultProvider = speech.ProviderVoicevox
		}
		voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(targetProvider, value)
		if err != nil {
			b.replyComponentEphemeral(e, "⚠️ "+err.Error())
			return
		}
		if targetProvider == speech.ProviderVoicevox {
			cfg.StyleID = styleID
		} else {
			cfg.DefaultVoiceID = voiceID
		}
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to save guild settings from select", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildStr)
		notice := fmt.Sprintf("✅ サーバー既定の声を **%s** に変更しました。", voiceLabel)
		_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, notice)...))
	}
}

func (b *Bot) handleModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(errMsgGuildOnly).WithEphemeral(true))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := *e.GuildID()
	guildStr := guildID.String()
	userStr := e.User().ID.String()
	customID := e.Data.CustomID
	canManage := hasManageGuild(e.Member())

	switch {
	case customID == customIDModalVoiceEdit:
		req, _, _, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load voice pref on modal submit", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericLoad)
			return
		}

		targetProvider := req.Provider
		if prov, ok := e.Data.OptRadioGroupValue("provider"); ok {
			if !isValidProvider(prov) {
				b.replyModalEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
				return
			}
			targetProvider = prov
		}

		voiceID := req.VoiceID
		styleID := req.StyleID
		alphaOpt := req.AlphaScale
		nativePitch := req.PitchScale
		if targetProvider != req.Provider {
			normCur := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
			nativePitch = speech.DenormalizePitchFromScale(targetProvider, normCur)
			styleID = speech.DefaultStyleID
			switch targetProvider {
			case speech.ProviderOpenJTalk:
				voiceID = speech.DefaultOpenJTalkVoiceID
			case speech.ProviderChibi:
				voiceID = speech.DefaultChibiVoiceID
				alphaOpt = nil
			case speech.ProviderVoicevox:
				voiceID = ""
				alphaOpt = nil
			}
		}

		if vals, ok := e.Data.OptStringValues("voice"); ok && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
			rawVal := strings.TrimSpace(vals[0])
			if targetProvider == req.Provider {
				vID, sID, _, parseErr := b.parseVoiceSelection(targetProvider, rawVal)
				if parseErr != nil {
					b.replyModalEphemeral(e, "⚠️ "+parseErr.Error())
					return
				}
				voiceID = vID
				styleID = sID
			}
		}

		speedRaw := strings.TrimSpace(e.Data.Text("speed"))
		speed, err := strconv.ParseFloat(speedRaw, 64)
		if err != nil || !isFiniteFloat(speed) || speed < speech.MinSpeedScale || speed > speech.MaxSpeedScale {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の数値で入力してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
			return
		}

		pitchRaw := strings.TrimSpace(e.Data.Text("pitch"))
		normPitch, err := strconv.ParseFloat(pitchRaw, 64)
		if err != nil || !isFiniteFloat(normPitch) || normPitch < speech.MinNormalizedPitch || normPitch > speech.MaxNormalizedPitch {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 声の高さは `%.1f` 〜 `+%.1f` の数値で入力してください。", speech.MinNormalizedPitch, speech.MaxNormalizedPitch))
			return
		}
		nativePitch = speech.DenormalizePitchFromScale(targetProvider, normPitch)

		pitch, alphaPtr, err := validateVoiceSetParams(targetProvider, &nativePitch, alphaOpt)
		if err != nil {
			b.replyModalEphemeral(e, "⚠️ "+err.Error())
			return
		}

		scope := "global"
		if sc, ok := e.Data.OptRadioGroupValue("scope"); ok && sc == "guild" {
			scope = "guild"
		}
		prefGuildID := ""
		scopeLabel := "全サーバー共通"
		if scope == "guild" {
			prefGuildID = guildStr
			scopeLabel = "このサーバー限定"
		}

		if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   targetProvider,
			VoiceID:    voiceID,
			StyleID:    styleID,
			SpeedScale: speed,
			PitchScale: pitch,
			AlphaScale: alphaPtr,
			IsAuto:     false,
		}); err != nil {
			b.logger.Error("failed to save voice pref from modal", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateUserPref(prefGuildID, userStr)
		// Switching back to "global" clears any manual guild override so the new global pref takes effect here immediately.
		if scope == "global" {
			if _, delErr := b.store.DeleteTTSUserPref(ctx, guildStr, userStr); delErr != nil {
				b.logger.Warn("failed to clear guild voice override when switching to global", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", delErr))
			}
			b.invalidateUserPref(guildStr, userStr)
		}

		updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.replyModalEphemeral(e, fmt.Sprintf("✅ ボイス設定を保存しました（%s）。", scopeLabel))
			return
		}
		notice := fmt.Sprintf("✅ ボイス設定を保存しました（%s）", scopeLabel)
		b.respondModalCardUpdate(e, b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice))

	case customID == customIDModalSettingsEdit:
		if !canManage {
			b.replyModalEphemeral(e, errMsgManageRequired)
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings on modal submit", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericLoad)
			return
		}
		origProvider := cfg.DefaultProvider
		if prov, ok := e.Data.OptRadioGroupValue("provider"); ok {
			if !isValidProvider(prov) {
				b.replyModalEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
				return
			}
			cfg.DefaultProvider = prov
			switch prov {
			case speech.ProviderOpenJTalk:
				if _, ok := speech.LookupOpenJTalkVoice(cfg.DefaultVoiceID); !ok {
					cfg.DefaultVoiceID = speech.DefaultOpenJTalkVoiceID
				}
			case speech.ProviderChibi:
				if _, ok := speech.LookupChibiVoice(cfg.DefaultVoiceID); !ok {
					cfg.DefaultVoiceID = speech.DefaultChibiVoiceID
				}
			case speech.ProviderVoicevox:
				if cfg.StyleID < 0 {
					cfg.StyleID = speech.DefaultStyleID
				}
			}
		}
		if vals, ok := e.Data.OptStringValues("voice"); ok && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" && cfg.DefaultProvider == origProvider {
			vID, sID, _, parseErr := b.parseVoiceSelection(cfg.DefaultProvider, strings.TrimSpace(vals[0]))
			if parseErr != nil {
				b.replyModalEphemeral(e, "⚠️ "+parseErr.Error())
				return
			}
			if cfg.DefaultProvider == speech.ProviderVoicevox {
				cfg.StyleID = sID
			} else {
				cfg.DefaultVoiceID = vID
			}
		}
		speedRaw := strings.TrimSpace(e.Data.Text("speed"))
		speed, err := strconv.ParseFloat(speedRaw, 64)
		if err != nil || !isFiniteFloat(speed) || speed < speech.MinSpeedScale || speed > speech.MaxSpeedScale {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 既定の読み上げ速度は `%.2f` 〜 `%.2f` の数値で入力してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
			return
		}
		volRaw := strings.TrimSpace(e.Data.Text("volume"))
		vol, err := strconv.Atoi(volRaw)
		if err != nil || vol < speech.MinVolumePercent || vol > speech.MaxVolumePercent {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ サーバー音量は `%d` 〜 `%d` の整数で入力してください。", speech.MinVolumePercent, speech.MaxVolumePercent))
			return
		}
		cfg.SpeedScale = speed
		cfg.VolumePercent = vol

		selectedOpts, _ := e.Data.OptCheckboxGroupValues("options")
		cfg.AutoAssignOpenJTalk = slices.Contains(selectedOpts, "auto_assign")
		cfg.AutoReadTextInVoice = slices.Contains(selectedOpts, "auto_read_tiv")
		cfg.ReadVCMembersOnly = slices.Contains(selectedOpts, "vc_members_only")
		cfg.AllowMemberDict = slices.Contains(selectedOpts, "allow_member_dict")

		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to save guild settings from modal", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildStr)
		b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
		b.respondModalCardUpdate(e, b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, "✅ サーバー既定設定を更新しました。"))

	case customID == guildprofile.CustomIDModal(ttsProfilePrefix):
		if !canManage {
			b.replyModalEphemeral(e, errMsgManageRequired)
			return
		}
		if err := e.DeferCreateMessage(true); err != nil {
			return
		}
		pCtx, pCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer pCancel()
		in, err := guildprofile.ParseUpdateFromModal(pCtx, e.Data, nil)
		if err != nil {
			_, _ = e.Client().Rest.UpdateInteractionResponse(
				e.ApplicationID(),
				e.Token(),
				discord.NewMessageUpdate().WithContent("⚠️ "+err.Error()),
			)
			return
		}
		notice, err := guildprofile.ApplyUpdate(pCtx, e.Client().Rest, guildID, in)
		if err != nil {
			notice = "⚠️ " + err.Error()
		}
		_, _ = e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(
				guildprofile.BuildCard(ttsProfilePrefix, "TTS 読み上げ", botAvatarURL(e.Client()), b.buildAutoBio(), ttsAccentColor, notice)...,
			),
		)

	case strings.HasPrefix(customID, customIDModalDictAddPrefix):
		guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings on dict add modal", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericLoad)
			return
		}
		if !canManage && !guildCfg.AllowMemberDict {
			b.replyModalEphemeral(e, errMsgDictPerm)
			return
		}
		page, _ := strconv.Atoi(strings.TrimPrefix(customID, customIDModalDictAddPrefix))
		pattern := strings.TrimSpace(e.Data.Text("pattern"))
		replacement := e.Data.Text("replacement")
		isRegex := false
		priority := 100
		if canManage {
			isRegex, _ = e.Data.OptBool("is_regex")
			if pRaw := strings.TrimSpace(e.Data.Text("priority")); pRaw != "" {
				p, err := strconv.Atoi(pRaw)
				if err != nil || p < 0 || p > 1000 {
					b.replyModalEphemeral(e, "⚠️ 優先度は `0` 〜 `1000` の整数で入力してください。")
					return
				}
				priority = p
			}
		} else if existing, err := b.store.ListTTSDictEntries(ctx, guildStr); err == nil {
			for _, ent := range existing {
				if !ent.IsRegex && ent.Pattern == pattern {
					priority = ent.Priority
					break
				}
			}
		}

		saved, err := b.saveDictEntry(ctx, guildStr, userStr, pattern, replacement, isRegex, priority)
		if err != nil {
			b.replyModalEphemeral(e, err.Error())
			return
		}
		kind := "単語"
		if saved.IsRegex {
			kind = "正規表現"
		}
		notice := fmt.Sprintf("✅ 辞書に登録しました（`#%d` / %s）: `%s` → `%s`", saved.EntryID, kind, saved.Pattern, saved.Replacement)
		entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
		if err != nil {
			b.replyModalEphemeral(e, notice)
			return
		}
		b.respondModalCardUpdate(e, buildDictListComponents(entries, page, canManage, guildCfg.AllowMemberDict, notice))

	case strings.HasPrefix(customID, customIDModalDictRemovePrefix):
		guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings on dict remove modal", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericLoad)
			return
		}
		if !canManage && !guildCfg.AllowMemberDict {
			b.replyModalEphemeral(e, errMsgDictPerm)
			return
		}
		page, _ := strconv.Atoi(strings.TrimPrefix(customID, customIDModalDictRemovePrefix))
		rawTarget := strings.TrimSpace(e.Data.Text("target"))
		entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to list dict entries on remove modal", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericList)
			return
		}
		target, errMsg := b.resolveDictRemovalTarget(entries, rawTarget, canManage)
		if errMsg != "" {
			b.replyModalEphemeral(e, errMsg)
			return
		}
		if target == nil {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 該当する辞書エントリが見つかりませんでした: `%s`", rawTarget))
			return
		}
		removed, found, err := b.removeDictEntry(ctx, guildStr, target.EntryID)
		if err != nil {
			b.logger.Error("failed to remove dict entry from modal", slog.String("guild_id", guildStr), slog.Int64("entry_id", target.EntryID), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericDelete)
			return
		}
		if !found {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 該当する辞書エントリが見つかりませんでした: `%s`", rawTarget))
			return
		}
		notice := fmt.Sprintf("🗑️ 辞書エントリ `#%d` を削除しました。", target.EntryID)
		if removed != nil {
			notice = fmt.Sprintf("🗑️ 辞書エントリ `#%d`（`%s` → `%s`）を削除しました。", removed.EntryID, removed.Pattern, removed.Replacement)
		}
		updatedEntries, err := b.store.ListTTSDictEntries(ctx, guildStr)
		if err != nil {
			b.replyModalEphemeral(e, notice)
			return
		}
		b.respondModalCardUpdate(e, buildDictListComponents(updatedEntries, page, canManage, guildCfg.AllowMemberDict, notice))
	}
}

func (b *Bot) respondModalCardUpdate(e *events.ModalSubmitInteractionCreate, components []discord.LayoutComponent) {
	if e.Message != nil {
		if err := e.UpdateMessage(discord.NewMessageUpdateV2(components...)); err == nil {
			return
		}
	}
	if err := e.CreateMessage(discord.NewMessageCreateV2(components...).WithEphemeral(true)); err != nil {
		b.logger.Debug("failed to respond to modal submit", slog.Any("err", err))
	}
}

func (b *Bot) replyComponentEphemeral(e *events.ComponentInteractionCreate, content string) {
	if err := e.CreateMessage(discord.NewMessageCreate().WithContent(content).WithEphemeral(true)); err != nil {
		b.logger.Debug("failed to send ephemeral component reply", slog.Any("err", err))
	}
}

func (b *Bot) replyModalEphemeral(e *events.ModalSubmitInteractionCreate, content string) {
	if err := e.CreateMessage(discord.NewMessageCreate().WithContent(content).WithEphemeral(true)); err != nil {
		b.logger.Debug("failed to send ephemeral modal reply", slog.Any("err", err))
	}
}
