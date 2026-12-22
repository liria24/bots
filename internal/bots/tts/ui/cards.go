package ui

import (
	"fmt"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/speech"
)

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

func BuildHelpComponents(avatarURL string, isOwner bool) []discord.LayoutComponent {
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
		discord.NewContainer(items...).WithAccentColor(AccentColor),
	}
}

func BuildHelpMessage(avatarURL string, isOwner bool) discord.MessageCreate {
	return discord.NewMessageCreateV2(BuildHelpComponents(avatarURL, isOwner)...).WithEphemeral(true)
}

func BuildJoinPanelComponents(vcID, textChID snowflake.ID, cfg GuildSettingsView, avatarURL string) []discord.LayoutComponent {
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
			discord.NewPrimaryButton("自分の声", CustomIDJoinOpenVoice).WithEmoji(discord.NewComponentEmoji("🎙️")),
			discord.NewSecondaryButton("スキップ", CustomIDJoinSkip).WithEmoji(discord.NewComponentEmoji("⏭️")),
			discord.NewDangerButton("切断", CustomIDJoinLeave).WithEmoji(discord.NewComponentEmoji("👋")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("キューをすべてスキップ", CustomIDJoinSkipAll).
						WithEmoji(discord.NewComponentEmoji("⏩")).
						WithDescription("再生中と待機中の読み上げを全消去"),
				).WithLabel("再生操作"),
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("読み替え辞書", CustomIDJoinOpenDict).
						WithEmoji(discord.NewComponentEmoji("📖")).
						WithDescription("単語・正規表現の読み替え一覧"),
					discord.NewDefaultMenuActionItem("サーバー既定設定", CustomIDJoinOpenSettings).
						WithEmoji(discord.NewComponentEmoji("⚙️")).
						WithDescription("既定エンジン・音量・併読設定"),
				).WithLabel("サーバー設定"),
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("ヘルプ", CustomIDJoinOpenHelp).
						WithEmoji(discord.NewComponentEmoji("❓")).
						WithDescription("使い方・コマンド一覧・ライセンス"),
				).WithLabel("その他"),
			),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(AccentColor),
	}
}

func BuildDisconnectedPanelComponents(avatarURL string) []discord.LayoutComponent {
	items := headerBlock(
		avatarURL,
		discord.NewTextDisplay("### 👋 ボイスチャンネルから切断しました"),
		discord.NewTextDisplay("再度読み上げを始める場合は `/join` を実行してください。"),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(MutedAccentColor),
	}
}

func BuildVoiceCard(
	req speech.SynthesisRequest,
	guildCfg GuildSettingsView,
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
		FormatVoiceSourceLabel(source),
		ProviderBadge(req.Provider, emojis),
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

	toggleLabel := FormatProviderName(NextProvider(req.Provider)) + " に切替"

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
			discord.NewStringSelectMenu(CustomIDVoiceSelectProvider, "エンジンを選択...", BuildProviderSelectOptions(req.Provider, emojis)...),
		),
	)
	if req.Provider == speech.ProviderVoicevox && len(speakerOptions) > 0 {
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(CustomIDVoiceSelectSpeaker, "キャラクターを選択...", speakerOptions...),
		))
	}
	if len(voiceOptions) > 0 {
		placeholder := "声をクイック変更..."
		if req.Provider == speech.ProviderVoicevox {
			placeholder = "スタイルを選択..."
		}
		items = append(items, discord.NewActionRow(
			discord.NewStringSelectMenu(CustomIDVoiceSelect, placeholder, voiceOptions...),
		))
	}
	if req.Provider == speech.ProviderVoicevox && totalSpeakers > 25 {
		items = append(items, discord.NewTextDisplay("-# 26 キャラクター以上は `/voice voice:` で検索できます。"))
	}
	items = append(items, discord.NewActionRow(
		discord.NewPrimaryButton("詳細設定を編集", CustomIDVoiceEdit).WithEmoji(discord.NewComponentEmoji("🎛️")),
		discord.NewSecondaryButton("ランダムに引き直す", CustomIDVoiceReroll).WithEmoji(emojis.ComponentEmoji(appemoji.EmojiTTSDice, "🎲")),
		discord.NewOverflowMenu(
			discord.NewOverflowMenuGroup(
				discord.NewDefaultMenuActionItem(toggleLabel, CustomIDVoiceToggleProvider).
					WithEmoji(discord.NewComponentEmoji("🔁")).
					WithDescription("次の読み上げエンジンへ切り替え"),
			).WithLabel("エンジン切替"),
			discord.NewOverflowMenuGroup(
				discord.NewDangerMenuActionItem("このサーバー限定をリセット", CustomIDVoiceResetGuild).
					WithDescription("このサーバーだけの個別設定を削除"),
				discord.NewDangerMenuActionItem("全サーバー共通をリセット", CustomIDVoiceResetGlobal).
					WithDescription("全サーバー共通の個別設定を削除"),
				discord.NewDangerMenuActionItem("すべてリセット", CustomIDVoiceResetAll).
					WithDescription("すべての個別設定を削除してサーバー既定へ"),
			).WithLabel("設定のリセット"),
		),
	))

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(AccentColor),
	}
}

func BuildDictListComponents(entries []DictEntryView, page int, canManage bool, allowMemberDict bool, notice string) []discord.LayoutComponent {
	totalPages := max(1, (len(entries)+DictPageSize-1)/DictPageSize)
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
		start := page * DictPageSize
		end := min(len(entries), start+DictPageSize)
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
			discord.NewSecondaryButton("前へ", fmt.Sprintf("%s%d", CustomIDDictPagePrefix, page-1)).
				WithEmoji(discord.NewComponentEmoji("◀️")).
				WithDisabled(page == 0),
			discord.NewSecondaryButton("次へ", fmt.Sprintf("%s%d", CustomIDDictPagePrefix, page+1)).
				WithEmoji(discord.NewComponentEmoji("▶️")).
				WithDisabled(page >= totalPages-1),
		)
	}
	if canManage {
		rowItems = append(rowItems,
			discord.NewPrimaryButton("ルールを追加", fmt.Sprintf("%s%d", CustomIDDictAddPrefix, page)).WithEmoji(discord.NewComponentEmoji("➕")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDangerMenuActionItem("ルールを削除", fmt.Sprintf("%s%d", CustomIDDictRemovePrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🗑️")).
						WithDescription("登録済みの単語または ID を削除"),
					discord.NewDefaultMenuActionItem("一覧を更新", fmt.Sprintf("%s%d", CustomIDDictRefreshPrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🔄")).
						WithDescription("最新の辞書内容を再読み込み"),
				).WithLabel("辞書操作"),
			),
		)
	} else if allowMemberDict {
		rowItems = append(rowItems,
			discord.NewPrimaryButton("単語を追加", fmt.Sprintf("%s%d", CustomIDDictAddPrefix, page)).WithEmoji(discord.NewComponentEmoji("➕")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDangerMenuActionItem("単語を削除", fmt.Sprintf("%s%d", CustomIDDictRemovePrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🗑️")).
						WithDescription("通常単語の登録を削除"),
					discord.NewDefaultMenuActionItem("一覧を更新", fmt.Sprintf("%s%d", CustomIDDictRefreshPrefix, page)).
						WithEmoji(discord.NewComponentEmoji("🔄")).
						WithDescription("最新の辞書内容を再読み込み"),
				).WithLabel("辞書操作"),
			),
		)
	} else {
		rowItems = append(rowItems,
			discord.NewSecondaryButton("一覧を更新", fmt.Sprintf("%s%d", CustomIDDictRefreshPrefix, page)).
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
		discord.NewContainer(items...).WithAccentColor(AccentColor),
	}
}

func BuildSettingsCard(
	cfg GuildSettingsView,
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
		ProviderBadge(cfg.DefaultProvider, emojis),
		voiceLabel,
		cfg.SpeedScale,
		cfg.VolumePercent,
		FormatBoolOnOff(cfg.AutoAssignOpenJTalk),
		FormatBoolOnOff(cfg.AutoReadTextInVoice),
		FormatBoolOnOff(cfg.ReadVCMembersOnly),
		FormatMemberDictLabel(cfg.AllowMemberDict),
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
			discord.NewStringSelectMenu(CustomIDSettingsSelectProvider, "既定エンジンを選択...", BuildProviderSelectOptions(cfg.DefaultProvider, emojis)...),
		))
		if cfg.DefaultProvider == speech.ProviderVoicevox && len(speakerOptions) > 0 {
			items = append(items, discord.NewActionRow(
				discord.NewStringSelectMenu(CustomIDSettingsSelectSpeaker, "既定キャラクターを選択...", speakerOptions...),
			))
		}
		if len(voiceOptions) > 0 {
			placeholder := "既定の声をクイック変更..."
			if cfg.DefaultProvider == speech.ProviderVoicevox {
				placeholder = "既定スタイルを選択..."
			}
			items = append(items, discord.NewActionRow(
				discord.NewStringSelectMenu(CustomIDSettingsSelectVoice, placeholder, voiceOptions...),
			))
		}
		if cfg.DefaultProvider == speech.ProviderVoicevox && totalSpeakers > 25 {
			items = append(items, discord.NewTextDisplay("-# 26 キャラクター以上は `/settings voice:` で検索できます。"))
		}
		toggleLabel := FormatProviderName(NextProvider(cfg.DefaultProvider)) + " に切替"
		items = append(items, discord.NewActionRow(
			discord.NewPrimaryButton("設定を編集", CustomIDSettingsEdit).WithEmoji(discord.NewComponentEmoji("⚙️")),
			discord.NewSecondaryButton(toggleLabel, CustomIDSettingsToggleProvider).WithEmoji(discord.NewComponentEmoji("🔁")),
			discord.NewOverflowMenu(
				discord.NewOverflowMenuGroup(
					discord.NewDefaultMenuActionItem("サーバー別プロフィール", CustomIDSettingsOpenProfile).
						WithEmoji(discord.NewComponentEmoji("🪪")).
						WithDescription("このサーバー専用の名前・アイコン・自己紹介"),
				).WithLabel("表示カスタマイズ"),
			),
		))
	} else {
		items = append(items, discord.NewTextDisplay("-# 設定を変更するには「サーバー管理」権限が必要です。"))
	}

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(AccentColor),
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
			FormatProviderName(key), ps.Requests, ps.CacheHitRate*100, ps.RTF, ps.P50Ms, ps.P95Ms, ps.Errors,
		)
	}
	return b.String()
}

func selectTelemetryWindow(snap speech.TelemetryResponse, window string) speech.TelemetryWindowSummary {
	switch NormalizeTelemetryWindow(window) {
	case TelemetryWindow24h:
		return snap.Last24h
	case TelemetryWindow7d:
		return snap.Last7d
	default:
		return snap.CurrentWindow
	}
}

func BuildTelemetryCardComponents(snap speech.TelemetryResponse, window string, avatarURL string) []discord.LayoutComponent {
	win := NormalizeTelemetryWindow(window)
	winLabel := TelemetryWindowLabel(win)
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
		res.Tier, res.ActiveVCs, res.RecentVVMs, FormatBoolOnOff(res.SingleEngineActive),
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
			winBtn("現在", CustomIDTelemetryWindowCurrent, win == TelemetryWindowCurrent),
			winBtn("24時間", CustomIDTelemetryWindow24h, win == TelemetryWindow24h),
			winBtn("7日間", CustomIDTelemetryWindow7d, win == TelemetryWindow7d),
			discord.NewSecondaryButton("更新", CustomIDTelemetryRefreshPrefix+win).WithEmoji(discord.NewComponentEmoji("🔄")),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(TelemetryAccent),
	}
}
