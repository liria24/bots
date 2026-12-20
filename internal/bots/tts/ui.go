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
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const (
	ttsAccentColor      = 0x22C55E
	ttsMutedAccentColor = 0x64748B
	dictPageSize        = 8

	customIDJoinSkip         = "tts:join:skip"
	customIDJoinLeave        = "tts:join:leave"
	customIDJoinOpenVoice    = "tts:join:open_voice"
	customIDJoinOpenDict     = "tts:join:open_dict"
	customIDJoinOpenSettings = "tts:join:open_settings"
	customIDJoinOpenHelp     = "tts:join:open_help"

	customIDVoiceSelect         = "tts:voice:select"
	customIDVoiceSelectProvider = "tts:voice:select_provider"
	customIDVoiceEdit           = "tts:voice:edit"
	customIDVoiceToggleProvider = "tts:voice:toggle_provider"
	customIDVoiceResetGuild     = "tts:voice:reset:guild"
	customIDVoiceResetGlobal    = "tts:voice:reset:global"
	customIDVoiceResetAll       = "tts:voice:reset:all"

	customIDDictPagePrefix    = "tts:dict:page:"
	customIDDictAdd           = "tts:dict:add"
	customIDDictRemove        = "tts:dict:remove"
	customIDDictRefreshPrefix = "tts:dict:refresh:"

	customIDSettingsSelectVoice    = "tts:settings:select_voice"
	customIDSettingsSelectProvider = "tts:settings:select_provider"
	customIDSettingsEdit           = "tts:settings:edit"
	customIDSettingsToggleProvider = "tts:settings:toggle_provider"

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

func buildProviderSelectOptions(current string) []discord.StringSelectMenuOption {
	return []discord.StringSelectMenuOption{
		discord.NewStringSelectMenuOption("Open JTalk", speech.ProviderOpenJTalk).
			WithDescription("超軽量・10 声種（既定）").
			WithDefault(current == speech.ProviderOpenJTalk),
		discord.NewStringSelectMenuOption("Chibi-TTS", speech.ProviderChibi).
			WithDescription("軽量ニューラル・ミオ / ヤマト").
			WithDefault(current == speech.ProviderChibi),
		discord.NewStringSelectMenuOption("VOICEVOX", speech.ProviderVoicevox).
			WithDescription("多話者・高表現力（オンデマンド起動）").
			WithDefault(current == speech.ProviderVoicevox),
	}
}

func formatBoolOnOff(v bool) string {
	if v {
		return "オン"
	}
	return "オフ"
}

func formatVoiceSourceLabel(source string) string {
	switch source {
	case "guild_override":
		return "このサーバー限定設定"
	case "global_pref":
		return "全サーバー共通設定"
	case "guild_default_auto":
		return "サーバー既定（自動振り分け）"
	default:
		return "サーバー既定"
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

func buildHelpComponents(avatarURL string) []discord.LayoutComponent {
	items := make([]discord.ContainerSubComponent, 0, 4)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("## 🗣️ TTS 読み上げ Bot ヘルプ"),
		discord.NewTextDisplay("Open JTalk・Chibi-TTS・VOICEVOX の 3 つのエンジンに対応した、Discord ボイスチャンネル読み上げ Bot です。"),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"基本操作",
				discord.NewTextDisplay(
					"`/join [text_channel]` 参加中の VC へ接続してチャットを読み上げ\n"+
						"`/leave` ボイスチャンネルから切断\n"+
						"`/skip` 現在再生中・待機中の読み上げをスキップ\n"+
						"`/speed <rate>` サーバー既定の読み上げ速度を変更（サーバー管理権限が必要）\n"+
						"`/volume <percent>` サーバーの読み上げ音量を変更（サーバー管理権限が必要）",
				),
			).WithExpanded(true),
			discord.NewCollapsibleItem(
				"自分のボイス設定",
				discord.NewTextDisplay(
					"`/voice show` 自分の現在の声設定を確認・ボタンやメニューから編集\n"+
						"`/voice set` エンジン・声種 / スタイル・速度・声の高さ・声質（Open JTalk 専用）を設定\n"+
						"`/voice reset` 個別設定をリセットしてサーバー既定へ戻す\n"+
						"※ 設定は「このサーバー限定 ＞ 全サーバー共通 ＞ サーバー既定」の順で適用されます。",
				),
			),
			discord.NewCollapsibleItem(
				"サーバー設定・読み替え辞書",
				discord.NewTextDisplay(
					"`/settings` サーバーの既定設定（エンジン・声・速度・音量・自動振り分け・VC 内チャット併読）を確認・変更\n"+
						"`/dict list` 読み替え辞書の一覧を表示（管理者は画面から追加・削除も可能）\n"+
						"`/dict add` / `/dict remove` 読み替えルールの追加・ID 指定削除（サーバー管理権限が必要）",
				),
			),
			discord.NewCollapsibleItem(
				"読み上げルール",
				discord.NewTextDisplay(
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
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func buildHelpMessage(avatarURL string) discord.MessageCreate {
	return discord.NewMessageCreateV2(buildHelpComponents(avatarURL)...).WithEphemeral(true)
}

func buildJoinPanelComponents(vcID, textChID snowflake.ID, cfg store.TTSGuildSettings, avatarURL string) []discord.LayoutComponent {
	items := make([]discord.ContainerSubComponent, 0, 5)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("### 🔊 ボイスチャンネルへ接続しました"),
		discord.NewTextDisplay(fmt.Sprintf(
			"接続先 VC: <#%s>\n読み上げ対象: <#%s>\nサーバー音量: `%d%%` / 既定速度: `%.2fx`",
			vcID.String(), textChID.String(), cfg.VolumePercent, cfg.SpeedScale,
		)),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			discord.NewSecondaryButton("スキップ", customIDJoinSkip).WithEmoji(discord.NewComponentEmoji("⏭️")),
			discord.NewDangerButton("切断", customIDJoinLeave).WithEmoji(discord.NewComponentEmoji("👋")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("自分の声を確認・変更", customIDJoinOpenVoice).
						WithEmoji(discord.NewComponentEmoji("🎙️")).
						WithDescription("自分専用のエンジン・声・速度を設定"),
				).WithLabel("個人設定"),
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
		styles := b.catalog.All()
		const maxOpts = 25
		selected := make([]speech.Style, 0, min(len(styles), maxOpts))
		foundCurrent := false
		for _, st := range styles {
			if st.ID == currentStyleID {
				foundCurrent = true
			}
			if len(selected) < maxOpts {
				selected = append(selected, st)
			}
		}
		if !foundCurrent && len(selected) == maxOpts {
			if cur, ok := b.catalog.Lookup(currentStyleID); ok {
				selected = append([]speech.Style{cur}, selected[:maxOpts-1]...)
			}
		} else if !foundCurrent {
			if cur, ok := b.catalog.Lookup(currentStyleID); ok {
				selected = append([]speech.Style{cur}, selected...)
			}
		}
		opts := make([]discord.StringSelectMenuOption, 0, len(selected))
		for _, st := range selected {
			label := clampChoiceName(st.DisplayName())
			opt := discord.NewStringSelectMenuOption(label, strconv.Itoa(st.ID)).
				WithDescription(fmt.Sprintf("スタイル ID: %d", st.ID)).
				WithDefault(st.ID == currentStyleID)
			opts = append(opts, opt)
		}
		return opts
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
	opts := b.buildVoiceSelectOptions(req.Provider, req.VoiceID, req.StyleID)
	return buildVoiceCardComponents(req, guildCfg, source, label, userAvatar, notice, opts)
}

func buildVoiceCardComponents(
	req speech.SynthesisRequest,
	guildCfg store.TTSGuildSettings,
	source string,
	voiceLabel string,
	userAvatarURL string,
	notice string,
	voiceOptions []discord.StringSelectMenuOption,
) []discord.LayoutComponent {
	summary := strings.Builder{}
	if notice != "" {
		summary.WriteString(notice)
		summary.WriteString("\n\n")
	}
	fmt.Fprintf(&summary,
		"適用元: **%s**\nエンジン: `%s`\n声: **%s**\n速度: `%.2fx` / サーバー音量: `%d%%`",
		formatVoiceSourceLabel(source),
		formatProviderName(req.Provider),
		voiceLabel,
		req.SpeedScale,
		guildCfg.VolumePercent,
	)

	detail := strings.Builder{}
	if req.Provider == speech.ProviderOpenJTalk {
		alphaText := "既定"
		if req.AlphaScale != nil {
			alphaText = fmt.Sprintf("%.3f", *req.AlphaScale)
		}
		fmt.Fprintf(&detail, "声の高さ（`pitch`）: `%.2f`\n声質・声の太さ（`alpha`）: `%s`\n", req.PitchScale, alphaText)
	} else {
		fmt.Fprintf(&detail, "声の高さ（`pitch`）: `%.2f`\n", req.PitchScale)
	}
	detail.WriteString("適用順位: このサーバー限定 ＞ 全サーバー共通 ＞ サーバー既定")

	toggleLabel := formatProviderName(nextProvider(req.Provider)) + " に切替"

	items := make([]discord.ContainerSubComponent, 0, 8)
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
			discord.NewStringSelectMenu(customIDVoiceSelectProvider, "エンジンを選択...", buildProviderSelectOptions(req.Provider)...),
		),
	)
	if len(voiceOptions) > 0 {
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(customIDVoiceSelect, "声をクイック変更...", voiceOptions...),
		))
	}
	items = append(items, discord.NewActionRow(
		discord.NewPrimaryButton("詳細設定を編集", customIDVoiceEdit).WithEmoji(discord.NewComponentEmoji("🎛️")),
		discord.NewSecondaryButton(toggleLabel, customIDVoiceToggleProvider).WithEmoji(discord.NewComponentEmoji("🔁")),
		discord.NewOverflowMenu(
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

func buildDictListComponents(entries []store.TTSDictEntry, page int, canManage bool, notice string) []discord.LayoutComponent {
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
			discord.NewPrimaryButton("ルールを追加", customIDDictAdd).WithEmoji(discord.NewComponentEmoji("➕")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDangerMenuActionItem("ID を指定して削除", customIDDictRemove).
						WithEmoji(discord.NewComponentEmoji("🗑️")).
						WithDescription("登録済みエントリを削除"),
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

	items := []discord.ContainerSubComponent{
		discord.NewTextDisplay(header.String()),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(body),
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"辞書の適用ルール",
				discord.NewTextDisplay("• 優先度が高い順（同じ場合は登録 ID 順）に適用されます\n• 正規表現パターンも登録できます\n• 1 サーバーあたり最大 200 件まで登録できます"),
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
	opts := b.buildVoiceSelectOptions(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	return buildSettingsCardComponents(cfg, label, avatarURL, canManage, notice, opts)
}

func buildSettingsCardComponents(
	cfg store.TTSGuildSettings,
	voiceLabel string,
	avatarURL string,
	canManage bool,
	notice string,
	voiceOptions []discord.StringSelectMenuOption,
) []discord.LayoutComponent {
	summary := strings.Builder{}
	if notice != "" {
		summary.WriteString(notice)
		summary.WriteString("\n\n")
	}
	fmt.Fprintf(&summary,
		"既定エンジン: `%s`\n既定の声: **%s**\n既定速度: `%.2fx` / サーバー音量: `%d%%`\nOpen JTalk 自動振り分け: `%s`\nVC 内チャット併読: `%s`",
		formatProviderName(cfg.DefaultProvider),
		voiceLabel,
		cfg.SpeedScale,
		cfg.VolumePercent,
		formatBoolOnOff(cfg.AutoAssignOpenJTalk),
		formatBoolOnOff(cfg.AutoReadTextInVoice),
	)

	items := make([]discord.ContainerSubComponent, 0, 6)
	items = append(items, headerBlock(
		avatarURL,
		discord.NewTextDisplay("### ⚙️ サーバー既定の TTS 設定"),
		discord.NewTextDisplay(summary.String()),
	)...)
	items = append(items, discord.NewSmallSeparator())

	if canManage {
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(customIDSettingsSelectProvider, "既定エンジンを選択...", buildProviderSelectOptions(cfg.DefaultProvider)...),
		))
		if len(voiceOptions) > 0 {
			items = append(items, discord.NewActionRow(
				discord.NewStringSelectMenu(customIDSettingsSelectVoice, "既定の声をクイック変更...", voiceOptions...),
			))
		}
		toggleLabel := formatProviderName(nextProvider(cfg.DefaultProvider)) + " に切替"
		items = append(items, discord.NewActionRow(
			discord.NewPrimaryButton("設定を編集", customIDSettingsEdit).WithEmoji(discord.NewComponentEmoji("⚙️")),
			discord.NewSecondaryButton(toggleLabel, customIDSettingsToggleProvider).WithEmoji(discord.NewComponentEmoji("🔁")),
		))
	} else {
		items = append(items, discord.NewTextDisplay("-# 設定を変更するには「サーバー管理」権限が必要です。"))
	}

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(ttsAccentColor),
	}
}

func buildVoiceEditModal(req speech.SynthesisRequest, currentScope string) discord.ModalCreate {
	speedVal := fmt.Sprintf("%.2f", req.SpeedScale)
	pitchDesc := "-12.0〜+12.0（標準: 0.0）"
	pitchVal := fmt.Sprintf("%.2f", req.PitchScale)
	switch req.Provider {
	case speech.ProviderVoicevox:
		pitchDesc = "-0.15〜+0.15（標準: 0.00）"
	case speech.ProviderChibi:
		pitchDesc = "-6.0〜+6.0（標準: 0.0）"
	}

	comps := []discord.LayoutComponent{
		discord.NewLabel(
			"読み上げ速度",
			discord.NewShortTextInput("speed").WithRequired(true).WithValue(speedVal).WithPlaceholder("例: 1.00"),
		).WithDescription("0.50〜2.00（標準: 1.00）"),
		discord.NewLabel(
			"声の高さ",
			discord.NewShortTextInput("pitch").WithRequired(true).WithValue(pitchVal).WithPlaceholder("例: 0.0"),
		).WithDescription(pitchDesc),
	}
	if req.Provider == speech.ProviderOpenJTalk {
		alphaInput := discord.NewShortTextInput("alpha").WithRequired(false).WithPlaceholder("空欄で既定値")
		if req.AlphaScale != nil {
			alphaInput = alphaInput.WithValue(fmt.Sprintf("%.3f", *req.AlphaScale))
		}
		comps = append(comps, discord.NewLabel("声質・声の太さ", alphaInput).WithDescription("0.40〜0.70（空欄で既定値）"))
	}
	comps = append(comps, discord.NewLabel(
		"設定の適用範囲",
		discord.NewRadioGroup(
			"scope",
			discord.NewRadioGroupOption("global", "全サーバー共通").WithDefault(currentScope != "guild"),
			discord.NewRadioGroupOption("guild", "このサーバー限定").WithDefault(currentScope == "guild"),
		).WithRequired(true),
	))

	return discord.NewModalCreate(customIDModalVoiceEdit, "ボイス詳細設定", comps...)
}

func buildSettingsEditModal(cfg store.TTSGuildSettings) discord.ModalCreate {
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
				discord.NewCheckboxGroupOption("auto_assign", "未設定ユーザーの声を自動振り分け").
					WithDescription("Open JTalk 使用時にユーザーごとに声を分散").
					WithDefault(cfg.AutoAssignOpenJTalk),
				discord.NewCheckboxGroupOption("auto_read_tiv", "VC 内チャットも併読する").
					WithDescription("別チャンネル指定時も VC 内蔵チャットを読み上げ").
					WithDefault(cfg.AutoReadTextInVoice),
			).WithRequired(false),
		),
	}
	return discord.NewModalCreate(customIDModalSettingsEdit, "サーバー既定 TTS 設定", comps...)
}

func buildDictAddModal(page int) discord.ModalCreate {
	return discord.NewModalCreate(
		fmt.Sprintf("%s%d", customIDModalDictAddPrefix, page),
		"読み替えルールを追加",
		discord.NewLabel(
			"読み替え前の単語（または正規表現）",
			discord.NewShortTextInput("pattern").WithRequired(true).WithMaxLength(speech.MaxDictPatternRunes),
		).WithDescription(fmt.Sprintf("最大 %d 文字", speech.MaxDictPatternRunes)),
		discord.NewLabel(
			"読み方",
			discord.NewShortTextInput("replacement").WithRequired(true).WithMaxLength(speech.MaxDictReplacementRunes),
		).WithDescription(fmt.Sprintf("ひらがな・カタカナ推奨（最大 %d 文字）", speech.MaxDictReplacementRunes)),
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

func buildDictRemoveModal(page int) discord.ModalCreate {
	return discord.NewModalCreate(
		fmt.Sprintf("%s%d", customIDModalDictRemovePrefix, page),
		"辞書エントリを削除",
		discord.NewLabel(
			"削除するエントリ ID",
			discord.NewShortTextInput("id").WithRequired(true).WithPlaceholder("例: 12"),
		).WithDescription("/dict list に表示される # の数字を入力"),
	)
}

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if err := b.guard.CheckInteraction(e.GuildID()); err != nil {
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
		if !b.pipeline.Skip(guildID) {
			b.replyComponentEphemeral(e, errMsgNotConnected)
			return
		}
		b.replyComponentEphemeral(e, "⏭️ 現在の読み上げと待機キューをスキップしました。")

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
		entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to list dict entries from panel", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericList)
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(buildDictListComponents(entries, 0, canManage, "")...).WithEphemeral(true))

	case customIDJoinOpenSettings:
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings from panel", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), canManage, "")...).WithEphemeral(true))

	case customIDJoinOpenHelp:
		_ = e.CreateMessage(buildHelpMessage(botAvatarURL(e.Client())))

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
		_ = e.Modal(buildVoiceEditModal(req, scope))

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
		newPref := store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   targetProvider,
			SpeedScale: req.SpeedScale,
			PitchScale: 0,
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

	case customIDDictAdd:
		if !canManage {
			b.replyComponentEphemeral(e, errMsgDictPerm)
			return
		}
		_ = e.Modal(buildDictAddModal(0))

	case customIDDictRemove:
		if !canManage {
			b.replyComponentEphemeral(e, errMsgDictPerm)
			return
		}
		_ = e.Modal(buildDictRemoveModal(0))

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
		_ = e.Modal(buildSettingsEditModal(cfg))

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

	default:
		switch {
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

func (b *Bot) updateDictListPage(ctx context.Context, e *events.ComponentInteractionCreate, guildStr string, page int, canManage bool, notice string) {
	entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to list dict entries", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericList)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(buildDictListComponents(entries, page, canManage, notice)...))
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
		newPref := store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   value,
			SpeedScale: req.SpeedScale,
			PitchScale: 0,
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

	case customIDVoiceSelect:
		req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
		if err != nil {
			b.logger.Error("failed to load voice pref for select", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(req.Provider, value)
		if err != nil {
			b.replyComponentEphemeral(e, "⚠️ "+err.Error())
			return
		}
		prefGuildID := ""
		if source == "guild_override" {
			prefGuildID = guildStr
		}
		if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userStr,
			Provider:   req.Provider,
			VoiceID:    voiceID,
			StyleID:    styleID,
			SpeedScale: req.SpeedScale,
			PitchScale: req.PitchScale,
			AlphaScale: req.AlphaScale,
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

	case customIDSettingsSelectVoice:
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
		voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(cfg.DefaultProvider, value)
		if err != nil {
			b.replyComponentEphemeral(e, "⚠️ "+err.Error())
			return
		}
		if cfg.DefaultProvider == speech.ProviderVoicevox {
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
	if err := b.guard.CheckInteraction(e.GuildID()); err != nil {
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

		speedRaw := strings.TrimSpace(e.Data.Text("speed"))
		speed, err := strconv.ParseFloat(speedRaw, 64)
		if err != nil || speed < speech.MinSpeedScale || speed > speech.MaxSpeedScale {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の数値で入力してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
			return
		}

		pitchRaw := strings.TrimSpace(e.Data.Text("pitch"))
		pitchVal, err := strconv.ParseFloat(pitchRaw, 64)
		if err != nil {
			b.replyModalEphemeral(e, "⚠️ 声の高さは数値で入力してください。")
			return
		}
		var alphaOpt *float64
		if req.Provider == speech.ProviderOpenJTalk {
			alphaRaw := strings.TrimSpace(e.Data.Text("alpha"))
			if alphaRaw != "" {
				a, err := strconv.ParseFloat(alphaRaw, 64)
				if err != nil {
					b.replyModalEphemeral(e, "⚠️ 声質・声の太さは数値または空欄で入力してください。")
					return
				}
				alphaOpt = &a
			}
		}
		pitch, alphaPtr, err := validateVoiceSetParams(req.Provider, &pitchVal, alphaOpt)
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
			Provider:   req.Provider,
			VoiceID:    req.VoiceID,
			StyleID:    req.StyleID,
			SpeedScale: speed,
			PitchScale: pitch,
			AlphaScale: alphaPtr,
		}); err != nil {
			b.logger.Error("failed to save voice pref from modal", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateUserPref(prefGuildID, userStr)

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
		speedRaw := strings.TrimSpace(e.Data.Text("speed"))
		speed, err := strconv.ParseFloat(speedRaw, 64)
		if err != nil || speed < speech.MinSpeedScale || speed > speech.MaxSpeedScale {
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

		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to save guild settings from modal", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildStr)
		b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
		b.respondModalCardUpdate(e, b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, "✅ サーバー既定設定を更新しました。"))

	case strings.HasPrefix(customID, customIDModalDictAddPrefix):
		if !canManage {
			b.replyModalEphemeral(e, errMsgDictPerm)
			return
		}
		page, _ := strconv.Atoi(strings.TrimPrefix(customID, customIDModalDictAddPrefix))
		pattern := e.Data.Text("pattern")
		replacement := e.Data.Text("replacement")
		isRegex, _ := e.Data.OptBool("is_regex")
		priority := 100
		if pRaw := strings.TrimSpace(e.Data.Text("priority")); pRaw != "" {
			p, err := strconv.Atoi(pRaw)
			if err != nil || p < 0 || p > 1000 {
				b.replyModalEphemeral(e, "⚠️ 優先度は `0` 〜 `1000` の整数で入力してください。")
				return
			}
			priority = p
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
		b.respondModalCardUpdate(e, buildDictListComponents(entries, page, true, notice))

	case strings.HasPrefix(customID, customIDModalDictRemovePrefix):
		if !canManage {
			b.replyModalEphemeral(e, errMsgDictPerm)
			return
		}
		page, _ := strconv.Atoi(strings.TrimPrefix(customID, customIDModalDictRemovePrefix))
		idRaw := strings.TrimSpace(strings.TrimPrefix(e.Data.Text("id"), "#"))
		id, err := strconv.ParseInt(idRaw, 10, 64)
		if err != nil || id < 1 {
			b.replyModalEphemeral(e, "⚠️ エントリ ID は 1 以上の整数で入力してください。")
			return
		}
		removed, found, err := b.removeDictEntry(ctx, guildStr, id)
		if err != nil {
			b.logger.Error("failed to remove dict entry from modal", slog.String("guild_id", guildStr), slog.Int64("entry_id", id), slog.Any("err", err))
			b.replyModalEphemeral(e, errMsgGenericDelete)
			return
		}
		if !found {
			b.replyModalEphemeral(e, fmt.Sprintf("⚠️ ID `%d` の辞書エントリは見つかりませんでした。", id))
			return
		}
		notice := fmt.Sprintf("🗑️ 辞書エントリ `#%d` を削除しました。", id)
		if removed != nil {
			notice = fmt.Sprintf("🗑️ 辞書エントリ `#%d`（`%s` → `%s`）を削除しました。", removed.EntryID, removed.Pattern, removed.Replacement)
		}
		entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
		if err != nil {
			b.replyModalEphemeral(e, notice)
			return
		}
		b.respondModalCardUpdate(e, buildDictListComponents(entries, page, true, notice))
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
