package ui

import (
	"fmt"
	"strconv"

	"github.com/disgoorg/disgo/discord"
	"github.com/liria24/bots/internal/speech"
)

func providerRadioLabel(label, current string) discord.LabelComponent {
	return discord.NewLabel(
		label,
		discord.NewRadioGroup(
			"provider",
			discord.NewRadioGroupOption(speech.ProviderVoicevox, "VOICEVOX").WithDefault(current == speech.ProviderVoicevox || (current != speech.ProviderOpenJTalk && current != speech.ProviderChibi)),
			discord.NewRadioGroupOption(speech.ProviderOpenJTalk, "Open JTalk").WithDefault(current == speech.ProviderOpenJTalk),
			discord.NewRadioGroupOption(speech.ProviderChibi, "Chibi-TTS").WithDefault(current == speech.ProviderChibi),
		).WithRequired(true),
	)
}

func optionalVoiceSelectLabel(label, description string, voiceOptions []discord.StringSelectMenuOption) (discord.LabelComponent, bool) {
	if len(voiceOptions) == 0 {
		return discord.LabelComponent{}, false
	}
	opts := voiceOptions
	if len(opts) > 25 {
		opts = opts[:25]
	}
	lbl := discord.NewLabel(
		label,
		discord.NewStringSelectMenu("voice", "現在の声のまま（変更時のみ選択）", opts...).WithRequired(false),
	)
	if description != "" {
		lbl = lbl.WithDescription(description)
	}
	return lbl, true
}

func BuildVoiceEditModal(req speech.SynthesisRequest, currentScope string, voiceOptions []discord.StringSelectMenuOption) discord.ModalCreate {
	speedVal := fmt.Sprintf("%.2f", req.SpeedScale)
	normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
	pitchVal := fmt.Sprintf("%.1f", normPitch)

	comps := []discord.LayoutComponent{providerRadioLabel("読み上げエンジン", req.Provider)}
	if lbl, ok := optionalVoiceSelectLabel("声・スタイル", "別エンジンへ変更した場合はその既定の声になります", voiceOptions); ok {
		comps = append(comps, lbl)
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

	return discord.NewModalCreate(CustomIDModalVoiceEdit, "ボイス詳細設定", comps...)
}

func BuildSettingsEditModal(cfg GuildSettingsView, voiceOptions []discord.StringSelectMenuOption) discord.ModalCreate {
	comps := []discord.LayoutComponent{providerRadioLabel("既定エンジン", cfg.DefaultProvider)}
	if lbl, ok := optionalVoiceSelectLabel("既定の声・スタイル", "", voiceOptions); ok {
		comps = append(comps, lbl)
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
	return discord.NewModalCreate(CustomIDModalSettingsEdit, "サーバー既定 TTS 設定", comps...)
}

func BuildDictAddModal(page int, allowAdvanced bool) discord.ModalCreate {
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
	return discord.NewModalCreate(fmt.Sprintf("%s%d", CustomIDModalDictAddPrefix, page), title, comps...)
}

func BuildDictRemoveModal(page int) discord.ModalCreate {
	return discord.NewModalCreate(
		fmt.Sprintf("%s%d", CustomIDModalDictRemovePrefix, page),
		"辞書エントリを削除",
		discord.NewLabel(
			"削除する単語または ID",
			discord.NewShortTextInput("target").WithRequired(true).WithPlaceholder("例: 単語名 または #12"),
		).WithDescription("登録済みの単語、または /dict list の #番号"),
	)
}
