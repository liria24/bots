package tts

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const (
	errMsgGuildOnly         = "このボットは許可されたサーバー内でのみ利用できます。"
	errMsgManageRequired    = "⛔ サーバー既定設定の変更には「サーバー管理」権限が必要です。"
	errMsgDictPerm          = "⛔ 辞書の編集には「サーバー管理」権限が必要です。"
	errMsgGenericLoad       = "❌ 設定の取得に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericSave       = "❌ 設定の保存に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericDelete     = "❌ 削除に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericList       = "❌ 一覧の取得に失敗しました。時間をおいて再度お試しください。"
	errMsgNotConnected      = "現在ボイスチャンネルに接続していません。"
	errMsgVCControlRequired = "⛔ この操作は同じボイスチャンネルに参加しているメンバー、またはサーバー管理権限を持つメンバーのみ実行できます。"
)

func (b *Bot) canControlActiveVC(guildID, userID snowflake.ID, member *discord.ResolvedMember) bool {
	return hasManageGuild(member) || b.pipeline.IsMemberInVC(guildID, userID)
}

func buildSlashCommands() []discord.ApplicationCommandCreate {
	minSpeed := speech.MinSpeedScale
	maxSpeed := speech.MaxSpeedScale
	minPitch := speech.MinOpenJTalkPitch
	maxPitch := speech.MaxOpenJTalkPitch
	minAlpha := speech.MinOpenJTalkAlpha
	maxAlpha := speech.MaxOpenJTalkAlpha
	minVolume := speech.MinVolumePercent
	maxVolume := speech.MaxVolumePercent
	minPriority := 0
	maxPriority := 1000
	minDictID := 1

	providerChoices := []discord.ApplicationCommandOptionChoiceString{
		{Name: "Open JTalk", Value: speech.ProviderOpenJTalk},
		{Name: "Chibi-TTS", Value: speech.ProviderChibi},
		{Name: "VOICEVOX", Value: speech.ProviderVoicevox},
	}

	cmds := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "join",
			Description: "参加中のVCに接続してチャットを読み上げ",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionChannel{
					Name:         "text_channel",
					Description:  "読み上げ対象のテキストチャンネル（省略時はコマンド実行チャンネル）",
					Required:     false,
					ChannelTypes: []discord.ChannelType{discord.ChannelTypeGuildText, discord.ChannelTypeGuildVoice},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "leave",
			Description: "ボイスチャンネルから切断",
		},
		discord.SlashCommandCreate{
			Name:        "skip",
			Description: "現在再生中・待機中の読み上げをスキップ",
		},
		discord.SlashCommandCreate{
			Name:        "speed",
			Description: "サーバー既定の読み上げ速度を変更（0.50〜2.00）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionFloat{
					Name:        "rate",
					Description: "読み上げ速度（0.50〜2.00、標準: 1.00）",
					Required:    true,
					MinValue:    &minSpeed,
					MaxValue:    &maxSpeed,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "volume",
			Description: "読み上げ音量を変更",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "percent",
					Description: "音量（10〜200%、標準: 100%）",
					Required:    true,
					MinValue:    &minVolume,
					MaxValue:    &maxVolume,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "voice",
			Description: "自分の読み上げボイス設定を管理",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "set",
					Description: "自分の声を設定",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "provider",
							Description: "読み上げエンジン",
							Required:    true,
							Choices:     providerChoices,
						},
						discord.ApplicationCommandOptionString{
							Name:         "voice",
							Description:  "声種 / スタイル",
							Required:     true,
							Autocomplete: true,
						},
						discord.ApplicationCommandOptionFloat{
							Name:        "speed",
							Description: "読み上げ速度（0.50〜2.00、標準: 1.00）",
							Required:    false,
							MinValue:    &minSpeed,
							MaxValue:    &maxSpeed,
						},
						discord.ApplicationCommandOptionFloat{
							Name:        "pitch",
							Description: "声の高さ（Open JTalk: -12〜+12 / Chibi-TTS: -6〜+6 / VOICEVOX: -0.15〜+0.15）",
							Required:    false,
							MinValue:    &minPitch,
							MaxValue:    &maxPitch,
						},
						discord.ApplicationCommandOptionFloat{
							Name:        "alpha",
							Description: "声質・声の太さ（Open JTalk 専用: 0.40〜0.70）",
							Required:    false,
							MinValue:    &minAlpha,
							MaxValue:    &maxAlpha,
						},
						discord.ApplicationCommandOptionString{
							Name:        "scope",
							Description: "設定の適用範囲（既定: 全サーバー共通）",
							Required:    false,
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "全サーバー共通", Value: "global"},
								{Name: "このサーバー限定", Value: "guild"},
							},
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "reset",
					Description: "自分のボイス設定をサーバー既定に戻す",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "scope",
							Description: "リセット対象（既定: すべて）",
							Required:    false,
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "すべて（サーバー限定＋全サーバー共通）", Value: "all"},
								{Name: "このサーバー限定のみ", Value: "guild"},
								{Name: "全サーバー共通のみ", Value: "global"},
							},
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "show",
					Description: "自分のボイス設定を確認・編集",
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "dict",
			Description: "サーバー別の読み替え辞書を管理",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "add",
					Description: "読み替えルールを追加・更新（サーバー管理権限が必要）",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "pattern",
							Description: "読み替え前の単語（または正規表現）",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "replacement",
							Description: "読み方（ひらがな・カタカナ推奨）",
							Required:    true,
						},
						discord.ApplicationCommandOptionBool{
							Name:        "is_regex",
							Description: "正規表現として扱う（既定: オフ）",
							Required:    false,
						},
						discord.ApplicationCommandOptionInt{
							Name:        "priority",
							Description: "優先度（大きいほど先に適用、0〜1000、既定: 100）",
							Required:    false,
							MinValue:    &minPriority,
							MaxValue:    &maxPriority,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "remove",
					Description: "辞書エントリを ID 指定で削除（サーバー管理権限が必要）",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionInt{
							Name:        "id",
							Description: "削除するエントリ ID（/dict list で確認）",
							Required:    true,
							MinValue:    &minDictID,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "このサーバーの読み替え辞書一覧を表示",
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "settings",
			Description: "サーバーの既定設定を確認・変更（サーバー管理権限が必要）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "provider",
					Description: "既定エンジン",
					Required:    false,
					Choices:     providerChoices,
				},
				discord.ApplicationCommandOptionString{
					Name:         "voice",
					Description:  "既定の声・スタイル",
					Required:     false,
					Autocomplete: true,
				},
				discord.ApplicationCommandOptionFloat{
					Name:        "speed",
					Description: "既定の読み上げ速度（0.50〜2.00）",
					Required:    false,
					MinValue:    &minSpeed,
					MaxValue:    &maxSpeed,
				},
				discord.ApplicationCommandOptionInt{
					Name:        "volume",
					Description: "サーバー音量（10〜200%、標準: 100%）",
					Required:    false,
					MinValue:    &minVolume,
					MaxValue:    &maxVolume,
				},
				discord.ApplicationCommandOptionBool{
					Name:        "auto_assign",
					Description: "未設定ユーザーの声を自動で振り分ける（Open JTalk）",
					Required:    false,
				},
				discord.ApplicationCommandOptionBool{
					Name:        "auto_read_text_in_voice",
					Description: "別チャンネル指定時も VC 内チャットを併読する",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "使い方・コマンド一覧・ライセンス表記を表示",
		},
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
}

func (b *Bot) handleCommand(e *events.ApplicationCommandInteractionCreate) {
	if err := b.guard.CheckInteraction(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(errMsgGuildOnly).WithEphemeral(true))
		return
	}
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}

	switch data.CommandName() {
	case "join":
		b.handleJoinCommand(e, data)
	case "leave", "skip", "speed", "volume":
		b.handleSimpleCommand(e, data, data.CommandName())
	case "voice":
		b.handleVoiceCommand(e, data)
	case "dict":
		b.handleDictCommand(e, data)
	case "settings":
		b.handleSettingsCommand(e, data)
	case "help":
		_ = e.CreateMessage(buildHelpMessage(botAvatarURL(e.Client())))
	}
}

func (b *Bot) handleJoinCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	guildID := *e.GuildID()

	// Validate and start Join before responding so errors remain ephemeral while success posts a public control panel.
	vs, ok := e.Client().Caches.VoiceState(guildID, e.User().ID)
	if !ok || vs.ChannelID == nil || *vs.ChannelID == 0 {
		b.replyEphemeral(e, "⚠️ 先にボイスチャンネルへ参加してから `/join` を実行してください。")
		return
	}
	vcID := *vs.ChannelID
	if ch, found := e.Client().Caches.Channel(vcID); found && ch.Type() == discord.ChannelTypeGuildStageVoice {
		b.replyEphemeral(e, "⚠️ ステージチャンネルは読み上げに対応していません。通常のボイスチャンネルをご利用ください。")
		return
	}

	textChID := e.Channel().ID()
	if optCh, ok := data.OptChannel("text_channel"); ok {
		if optCh.Type == discord.ChannelTypeGuildStageVoice {
			b.replyEphemeral(e, "⚠️ ステージチャンネルは選択できません。")
			return
		}
		textChID = optCh.ID
	}

	initialMembers := make(map[snowflake.ID]struct{})
	for memberVS := range e.Client().Caches.VoiceStates(guildID) {
		if memberVS.ChannelID == nil || *memberVS.ChannelID != vcID || memberVS.UserID == e.Client().ID() {
			continue
		}
		if m, mOK := e.Client().Caches.Member(guildID, memberVS.UserID); mOK && m.User.Bot {
			continue
		}
		initialMembers[memberVS.UserID] = struct{}{}
	}
	initialMembers[e.User().ID] = struct{}{}

	if err := b.pipeline.Join(context.Background(), guildID, vcID, textChID, initialMembers, func(openErr error) {
		if openErr != nil {
			b.logger.Error("async voice open failed", slog.String("guild_id", guildID.String()), slog.Any("err", openErr))
		}
	}); err != nil {
		b.logger.Error("failed to start voice join", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		b.replyEphemeral(e, "❌ ボイス接続の開始に失敗しました。時間をおいて再度お試しください。")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := b.defaultGuildSettings(guildID.String())
	if b.store != nil {
		if loaded, err := b.store.GetTTSGuildSettings(ctx, guildID.String()); err == nil {
			cfg = loaded
		} else {
			b.logger.Warn("failed to load guild settings on /join", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
	}
	b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
	// Trigger caller-only prewarm ONLY after Join succeeds (Open JTalk callers never wake voicevox-go).
	b.handleJoinPrewarm(guildID, e.User().ID)

	panel := buildJoinPanelComponents(vcID, textChID, cfg, botAvatarURL(e.Client()))
	if err := e.CreateMessage(discord.NewMessageCreateV2(panel...)); err != nil {
		b.logger.Warn("failed to send /join control panel", slog.String("guild_id", guildID.String()), slog.Any("err", err))
	}
}

func (b *Bot) handleSimpleCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData, action string) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := *e.GuildID()

	switch action {
	case "leave":
		if _, _, connected := b.pipeline.MonitoredChannels(guildID); connected && !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
			b.editDeferred(e, errMsgVCControlRequired)
			return
		}
		if !b.pipeline.Leave(ctx, guildID) {
			if b.store != nil {
				_ = b.store.DeleteTTSActiveSession(ctx, guildID.String())
			}
			b.editDeferred(e, errMsgNotConnected)
			return
		}
		if b.store != nil {
			_ = b.store.DeleteTTSActiveSession(ctx, guildID.String())
		}
		b.editDeferred(e, "👋 ボイスチャンネルから切断しました。")

	case "skip":
		if _, _, connected := b.pipeline.MonitoredChannels(guildID); connected && !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
			b.editDeferred(e, errMsgVCControlRequired)
			return
		}
		if !b.pipeline.Skip(guildID) {
			b.editDeferred(e, errMsgNotConnected)
			return
		}
		b.editDeferred(e, "⏭️ 現在の読み上げと待機キューをスキップしました。")

	case "speed":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, errMsgManageRequired)
			return
		}
		rate := data.Float("rate")
		if rate < speech.MinSpeedScale || rate > speech.MaxSpeedScale {
			b.editDeferred(e, fmt.Sprintf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の範囲で指定してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String())
		if err != nil {
			b.logger.Error("failed to get guild settings for /speed", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericLoad)
			return
		}
		cfg.SpeedScale = rate
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to save guild settings for /speed", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildID.String())
		b.editDeferred(e, fmt.Sprintf("✅ サーバー既定の読み上げ速度を `%.2fx` に設定しました（個人ボイス設定があるユーザーはそちらが優先されます）。", rate))

	case "volume":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, errMsgManageRequired)
			return
		}
		percent := data.Int("percent")
		if percent < speech.MinVolumePercent || percent > speech.MaxVolumePercent {
			b.editDeferred(e, fmt.Sprintf("⚠️ 音量は `%d` 〜 `%d`%% の範囲で指定してください。", speech.MinVolumePercent, speech.MaxVolumePercent))
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String())
		if err != nil {
			b.logger.Error("failed to get guild settings for /volume", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericLoad)
			return
		}
		cfg.VolumePercent = percent
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.logger.Error("failed to save guild settings for /volume", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericSave)
			return
		}
		b.invalidateGuildSettings(guildID.String())
		b.editDeferred(e, fmt.Sprintf("🔊 このサーバーの読み上げ音量を `%d%%` に設定しました（標準: 100%%）。", percent))
	}
}

func isValidProvider(provider string) bool {
	switch provider {
	case speech.ProviderOpenJTalk, speech.ProviderChibi, speech.ProviderVoicevox:
		return true
	default:
		return false
	}
}

func validateVoiceSetParams(provider string, pitchOpt *float64, alphaOpt *float64) (float64, *float64, error) {
	pitch := 0.0
	switch provider {
	case speech.ProviderVoicevox:
		if alphaOpt != nil {
			return 0, nil, fmt.Errorf("声質・声の太さ（`alpha`）は Open JTalk 専用の設定です（VOICEVOX では指定できません）。")
		}
		if pitchOpt != nil {
			if *pitchOpt < speech.MinVoicevoxPitch || *pitchOpt > speech.MaxVoicevoxPitch {
				return 0, nil, fmt.Errorf("VOICEVOX の声の高さ（`pitch`）は `%.2f` 〜 `+%.2f` の範囲で指定してください（指定値: `%.2f`）。",
					speech.MinVoicevoxPitch, speech.MaxVoicevoxPitch, *pitchOpt)
			}
			pitch = *pitchOpt
		}
		return pitch, nil, nil
	case speech.ProviderChibi:
		if alphaOpt != nil {
			return 0, nil, fmt.Errorf("声質・声の太さ（`alpha`）は Open JTalk 専用の設定です（Chibi-TTS では指定できません）。")
		}
		if pitchOpt != nil {
			if *pitchOpt < speech.MinChibiPitch || *pitchOpt > speech.MaxChibiPitch {
				return 0, nil, fmt.Errorf("Chibi-TTS の声の高さ（`pitch`）は `%.1f` 〜 `+%.1f` の範囲で指定してください（指定値: `%.2f`）。",
					speech.MinChibiPitch, speech.MaxChibiPitch, *pitchOpt)
			}
			pitch = *pitchOpt
		}
		return pitch, nil, nil
	}

	if pitchOpt != nil {
		if *pitchOpt < speech.MinOpenJTalkPitch || *pitchOpt > speech.MaxOpenJTalkPitch {
			return 0, nil, fmt.Errorf("Open JTalk の声の高さ（`pitch`）は `%.1f` 〜 `+%.1f` の範囲で指定してください（指定値: `%.2f`）。",
				speech.MinOpenJTalkPitch, speech.MaxOpenJTalkPitch, *pitchOpt)
		}
		pitch = *pitchOpt
	}
	var alphaPtr *float64
	if alphaOpt != nil {
		if *alphaOpt < speech.MinOpenJTalkAlpha || *alphaOpt > speech.MaxOpenJTalkAlpha {
			return 0, nil, fmt.Errorf("Open JTalk の声質・声の太さ（`alpha`）は `%.2f` 〜 `%.2f` の範囲で指定してください（指定値: `%.3f`）。",
				speech.MinOpenJTalkAlpha, speech.MaxOpenJTalkAlpha, *alphaOpt)
		}
		v := *alphaOpt
		alphaPtr = &v
	}
	return pitch, alphaPtr, nil
}

func (b *Bot) handleVoiceCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}
	guildID := e.GuildID().String()
	userID := e.User().ID.String()
	avatarURL := e.User().EffectiveAvatarURL()

	switch sub {
	case "set":
		provider := data.String("provider")
		if !isValidProvider(provider) {
			b.editDeferred(e, "⚠️ 無効な読み上げエンジンです（Open JTalk / Chibi-TTS / VOICEVOX から選択してください）。")
			return
		}
		voiceInput := strings.TrimSpace(data.String("voice"))
		voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(provider, voiceInput)
		if err != nil {
			b.editDeferred(e, "⚠️ "+err.Error())
			return
		}

		speed := 1.0
		if s, ok := data.OptFloat("speed"); ok {
			if s < speech.MinSpeedScale || s > speech.MaxSpeedScale {
				b.editDeferred(e, fmt.Sprintf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の範囲で指定してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
				return
			}
			speed = s
		}
		var pitchOpt, alphaOpt *float64
		if p, ok := data.OptFloat("pitch"); ok {
			pitchOpt = &p
		}
		if a, ok := data.OptFloat("alpha"); ok {
			alphaOpt = &a
		}
		pitch, alphaPtr, err := validateVoiceSetParams(provider, pitchOpt, alphaOpt)
		if err != nil {
			b.editDeferred(e, "⚠️ "+err.Error())
			return
		}

		scope := "global"
		if sc, ok := data.OptString("scope"); ok && sc == "guild" {
			scope = "guild"
		}
		prefGuildID := ""
		scopeLabel := "全サーバー共通"
		if scope == "guild" {
			prefGuildID = guildID
			scopeLabel = "このサーバー限定"
		}

		if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
			GuildID:    prefGuildID,
			UserID:     userID,
			Provider:   provider,
			VoiceID:    voiceID,
			StyleID:    styleID,
			SpeedScale: speed,
			PitchScale: pitch,
			AlphaScale: alphaPtr,
		}); err != nil {
			b.logger.Error("failed to save user voice pref", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericSave)
			return
		}
		b.invalidateUserPref(prefGuildID, userID)

		req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
		if err != nil {
			b.logger.Warn("failed to reload user voice pref after save", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
			alphaText := "既定"
			if alphaPtr != nil {
				alphaText = fmt.Sprintf("%.3f", *alphaPtr)
			}
			extra := ""
			if provider == speech.ProviderOpenJTalk {
				extra = fmt.Sprintf(" / 声質: `%s`", alphaText)
			}
			b.editDeferred(e, fmt.Sprintf(
				"✅ ボイス設定を保存しました（%s）\nエンジン: `%s` / 声: **%s** / 速度: `%.2fx` / 声の高さ: `%.2f`%s",
				scopeLabel, formatProviderName(provider), voiceLabel, speed, pitch, extra,
			))
			return
		}
		notice := fmt.Sprintf("✅ ボイス設定を保存しました（%s）", scopeLabel)
		b.editDeferredV2(e, b.buildVoiceCardForRequest(req, guildCfg, source, avatarURL, notice))

	case "reset":
		scope := "all"
		if sc, ok := data.OptString("scope"); ok && (sc == "guild" || sc == "global" || sc == "all") {
			scope = sc
		}
		notice, err := b.resetUserVoicePref(ctx, guildID, userID, scope)
		if err != nil {
			b.logger.Error("failed to reset user voice pref", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.String("scope", scope), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericDelete)
			return
		}
		b.editDeferred(e, notice)

	case "show":
		req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
		if err != nil {
			b.logger.Error("failed to load user voice pref", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericLoad)
			return
		}
		b.editDeferredV2(e, b.buildVoiceCardForRequest(req, guildCfg, source, avatarURL, ""))

	default:
		b.editDeferred(e, "⚠️ 未対応のサブコマンドです。")
	}
}

func (b *Bot) resetUserVoicePref(ctx context.Context, guildID, userID, scope string) (string, error) {
	switch scope {
	case "guild":
		deleted, err := b.store.DeleteTTSUserPref(ctx, guildID, userID)
		if err != nil {
			return "", err
		}
		b.invalidateUserPref(guildID, userID)
		if !deleted {
			return "このサーバー限定の個別設定はありません。", nil
		}
		return "🔄 このサーバー限定のボイス設定をリセットしました。", nil
	case "global":
		deleted, err := b.store.DeleteTTSUserPref(ctx, "", userID)
		if err != nil {
			return "", err
		}
		b.invalidateUserPref("", userID)
		if !deleted {
			return "全サーバー共通の個別設定はありません。", nil
		}
		return "🔄 全サーバー共通のボイス設定をリセットしました。", nil
	default:
		n, err := b.store.DeleteAllTTSUserPrefs(ctx, guildID, userID)
		if err != nil {
			return "", err
		}
		b.invalidateUserPref("", userID)
		if n == 0 {
			return "個別設定は登録されていません（既にサーバー既定を使用しています）。", nil
		}
		return "🔄 個別ボイス設定をすべてリセットしました（サーバー既定へ戻ります）。", nil
	}
}

func (b *Bot) handleSettingsCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := e.GuildID().String()
	canManage := hasManageGuild(e.Member())

	provOpt, hasProv := data.OptString("provider")
	voiceOpt, hasVoice := data.OptString("voice")
	speedOpt, hasSpeed := data.OptFloat("speed")
	volOpt, hasVol := data.OptInt("volume")
	autoAssignOpt, hasAutoAssign := data.OptBool("auto_assign")
	autoReadOpt, hasAutoRead := data.OptBool("auto_read_text_in_voice")
	hasAnyUpdate := hasProv || hasVoice || hasSpeed || hasVol || hasAutoAssign || hasAutoRead

	if hasAnyUpdate && !canManage {
		b.editDeferred(e, errMsgManageRequired)
		return
	}

	cfg, err := b.store.GetTTSGuildSettings(ctx, guildID)
	if err != nil {
		b.logger.Error("failed to get guild settings", slog.String("guild_id", guildID), slog.Any("err", err))
		b.editDeferred(e, errMsgGenericLoad)
		return
	}

	if !hasAnyUpdate {
		b.editDeferredV2(e, b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), canManage, ""))
		return
	}

	if hasProv {
		if !isValidProvider(provOpt) {
			b.editDeferred(e, "⚠️ 無効な読み上げエンジンです（Open JTalk / Chibi-TTS / VOICEVOX から選択してください）。")
			return
		}
		cfg.DefaultProvider = provOpt
	}
	if hasVoice && strings.TrimSpace(voiceOpt) != "" {
		voiceID, styleID, _, err := b.parseVoiceSelection(cfg.DefaultProvider, voiceOpt)
		if err != nil {
			b.editDeferred(e, "⚠️ "+err.Error())
			return
		}
		if cfg.DefaultProvider == speech.ProviderVoicevox {
			cfg.StyleID = styleID
		} else {
			cfg.DefaultVoiceID = voiceID
		}
	} else if hasProv {
		if cfg.DefaultProvider == speech.ProviderChibi {
			if _, ok := speech.LookupChibiVoice(cfg.DefaultVoiceID); !ok {
				cfg.DefaultVoiceID = speech.DefaultChibiVoiceID
			}
		} else if cfg.DefaultProvider == speech.ProviderOpenJTalk {
			if _, ok := speech.LookupOpenJTalkVoice(cfg.DefaultVoiceID); !ok {
				cfg.DefaultVoiceID = speech.DefaultOpenJTalkVoiceID
			}
		}
	}
	if hasSpeed {
		if speedOpt < speech.MinSpeedScale || speedOpt > speech.MaxSpeedScale {
			b.editDeferred(e, fmt.Sprintf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の範囲で指定してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
			return
		}
		cfg.SpeedScale = speech.ClampSpeedScale(speedOpt)
	}
	if hasVol {
		if volOpt < speech.MinVolumePercent || volOpt > speech.MaxVolumePercent {
			b.editDeferred(e, fmt.Sprintf("⚠️ 音量は `%d` 〜 `%d`%% の範囲で指定してください。", speech.MinVolumePercent, speech.MaxVolumePercent))
			return
		}
		cfg.VolumePercent = volOpt
	}
	if hasAutoAssign {
		cfg.AutoAssignOpenJTalk = autoAssignOpt
	}
	if hasAutoRead {
		cfg.AutoReadTextInVoice = autoReadOpt
	}

	if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
		b.logger.Error("failed to save guild settings", slog.String("guild_id", guildID), slog.Any("err", err))
		b.editDeferred(e, errMsgGenericSave)
		return
	}
	b.invalidateGuildSettings(guildID)
	if hasAutoRead && e.GuildID() != nil {
		b.pipeline.SetAutoReadVCChat(*e.GuildID(), cfg.AutoReadTextInVoice)
	}

	b.editDeferredV2(e, b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), canManage, "✅ サーバー既定設定を更新しました。"))
}

func (b *Bot) handleDictCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}
	guildID := e.GuildID().String()
	userID := e.User().ID.String()
	canManage := hasManageGuild(e.Member())

	switch sub {
	case "add":
		if !canManage {
			b.editDeferred(e, errMsgDictPerm)
			return
		}
		pattern := data.String("pattern")
		replacement := data.String("replacement")
		isRegex, _ := data.OptBool("is_regex")
		priority := 100
		if p, ok := data.OptInt("priority"); ok {
			priority = p
		}
		if priority < 0 || priority > 1000 {
			b.editDeferred(e, "⚠️ 優先度は `0` 〜 `1000` の範囲で指定してください。")
			return
		}

		saved, err := b.saveDictEntry(ctx, guildID, userID, pattern, replacement, isRegex, priority)
		if err != nil {
			b.editDeferred(e, err.Error())
			return
		}

		kind := "単語"
		if saved.IsRegex {
			kind = "正規表現"
		}
		b.editDeferred(e, fmt.Sprintf(
			"✅ 辞書に登録しました（ID: `#%d` / %s / 優先度 `%d`）\n`%s` → `%s`",
			saved.EntryID, kind, saved.Priority, saved.Pattern, saved.Replacement,
		))

	case "remove":
		if !canManage {
			b.editDeferred(e, errMsgDictPerm)
			return
		}
		id := int64(data.Int("id"))
		removed, found, err := b.removeDictEntry(ctx, guildID, id)
		if err != nil {
			b.logger.Error("failed to delete dict entry", slog.String("guild_id", guildID), slog.Int64("entry_id", id), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericDelete)
			return
		}
		if !found {
			b.editDeferred(e, fmt.Sprintf("⚠️ ID `%d` の辞書エントリは見つかりませんでした。", id))
			return
		}
		if removed != nil {
			b.editDeferred(e, fmt.Sprintf("🗑️ 辞書エントリ `#%d`（`%s` → `%s`）を削除しました。", removed.EntryID, removed.Pattern, removed.Replacement))
			return
		}
		b.editDeferred(e, fmt.Sprintf("🗑️ 辞書エントリ `#%d` を削除しました。", id))

	case "list":
		entries, err := b.store.ListTTSDictEntries(ctx, guildID)
		if err != nil {
			b.logger.Error("failed to list dict entries", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericList)
			return
		}
		b.editDeferredV2(e, buildDictListComponents(entries, 0, canManage, ""))

	default:
		b.editDeferred(e, "⚠️ 未対応のサブコマンドです。")
	}
}

func (b *Bot) saveDictEntry(ctx context.Context, guildID, userID, pattern, replacement string, isRegex bool, priority int) (store.TTSDictEntry, error) {
	draft := store.TTSDictEntry{
		GuildID:     guildID,
		Pattern:     pattern,
		IsRegex:     isRegex,
		Replacement: replacement,
		Priority:    priority,
		CreatedBy:   userID,
	}
	if _, err := speech.ValidateAndCompileDictEntry(draft); err != nil {
		return store.TTSDictEntry{}, fmt.Errorf("⚠️ %s", err.Error())
	}

	existing, err := b.store.ListTTSDictEntries(ctx, guildID)
	if err != nil {
		b.logger.Error("failed to list dict entries for add", slog.String("guild_id", guildID), slog.Any("err", err))
		return store.TTSDictEntry{}, fmt.Errorf("%s", errMsgGenericLoad)
	}
	trimmedPattern := strings.TrimSpace(pattern)
	alreadyExists := false
	for _, ent := range existing {
		if ent.Pattern == trimmedPattern && ent.IsRegex == isRegex {
			alreadyExists = true
			break
		}
	}
	if !alreadyExists && len(existing) >= speech.MaxDictEntriesPerGuild {
		return store.TTSDictEntry{}, fmt.Errorf("⚠️ 1サーバーあたりの辞書上限（%d 件）に達しています。", speech.MaxDictEntriesPerGuild)
	}
	draft.Pattern = trimmedPattern

	saved, err := b.store.UpsertTTSDictEntry(ctx, draft)
	if err != nil {
		b.logger.Error("failed to upsert dict entry", slog.String("guild_id", guildID), slog.Any("err", err))
		return store.TTSDictEntry{}, fmt.Errorf("%s", errMsgGenericSave)
	}
	b.dictCache.Invalidate(guildID)
	return saved, nil
}

func (b *Bot) removeDictEntry(ctx context.Context, guildID string, id int64) (*store.TTSDictEntry, bool, error) {
	var target *store.TTSDictEntry
	entries, err := b.store.ListTTSDictEntries(ctx, guildID)
	if err == nil {
		for i := range entries {
			if entries[i].EntryID == id {
				copied := entries[i]
				target = &copied
				break
			}
		}
	}
	deleted, err := b.store.DeleteTTSDictEntry(ctx, guildID, id)
	if err != nil {
		return nil, false, err
	}
	if !deleted {
		return nil, false, nil
	}
	b.dictCache.Invalidate(guildID)
	return target, true, nil
}

func (b *Bot) resolveAutocompleteProvider(ctx context.Context, guildID, userID, cmdName, optProvider string) string {
	if p := strings.TrimSpace(optProvider); p != "" {
		return p
	}
	if guildID != "" && b.store != nil {
		if cmdName == "settings" {
			if cfg, err := b.store.GetTTSGuildSettings(ctx, guildID); err == nil && cfg.DefaultProvider != "" {
				return cfg.DefaultProvider
			}
		} else if userID != "" {
			if req, _, _, err := b.resolveUserSynthesisRequest(ctx, guildID, userID); err == nil && req.Provider != "" {
				return req.Provider
			}
		}
	}
	return speech.ProviderOpenJTalk
}

func (b *Bot) onAutocomplete(e *events.AutocompleteInteractionCreate) {
	if err := b.guard.CheckInteraction(e.GuildID()); err != nil {
		return
	}
	data := e.Data
	switch data.CommandName {
	case "voice":
		if data.SubCommandName == nil || *data.SubCommandName != "set" {
			return
		}
	case "settings":
	default:
		return
	}
	focused := data.Focused()
	if focused.Name != "voice" {
		return
	}
	query := strings.TrimSpace(focused.String())

	optProvider, _ := data.OptString("provider")
	guildID := ""
	if e.GuildID() != nil {
		guildID = e.GuildID().String()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	provider := b.resolveAutocompleteProvider(ctx, guildID, e.User().ID.String(), data.CommandName, optProvider)
	cancel()

	var choices []discord.AutocompleteChoice
	switch provider {
	case speech.ProviderVoicevox:
		for _, st := range b.catalog.Search(query, 25) {
			name := clampChoiceName(fmt.Sprintf("%s (ID: %d)", st.DisplayName(), st.ID))
			choices = append(choices, discord.AutocompleteChoiceString{
				Name:  name,
				Value: strconv.Itoa(st.ID),
			})
		}
	case speech.ProviderChibi:
		for _, v := range speech.SearchChibiVoices(query, 25) {
			choices = append(choices, discord.AutocompleteChoiceString{
				Name:  clampChoiceName(v.Name),
				Value: v.ID,
			})
		}
	default:
		for _, v := range speech.SearchOpenJTalkVoices(query, 25) {
			choices = append(choices, discord.AutocompleteChoiceString{
				Name:  clampChoiceName(v.Name),
				Value: v.ID,
			})
		}
	}
	_ = e.AutocompleteResult(choices)
}

func (b *Bot) parseVoiceSelection(provider, raw string) (voiceID string, styleID int, label string, err error) {
	switch provider {
	case speech.ProviderVoicevox:
		if id, convErr := strconv.Atoi(raw); convErr == nil && id >= 0 {
			if st, ok := b.catalog.Lookup(id); ok {
				return "", st.ID, fmt.Sprintf("%s (ID: %d)", st.DisplayName(), st.ID), nil
			}
			if b.catalog.IsSynced() {
				return "", 0, "", fmt.Errorf("存在しない VOICEVOX スタイル ID です: %d（表示される候補から選択してください）", id)
			}
			return "", id, fmt.Sprintf("スタイル %d", id), nil
		}
		matches := b.catalog.Search(raw, 1)
		if len(matches) == 1 && strings.EqualFold(matches[0].DisplayName(), raw) {
			return "", matches[0].ID, fmt.Sprintf("%s (ID: %d)", matches[0].DisplayName(), matches[0].ID), nil
		}
		return "", 0, "", fmt.Errorf("VOICEVOX のスタイル ID（数値）または表示される候補から選択してください: %q", raw)
	case speech.ProviderChibi:
		v, ok := speech.LookupChibiVoice(raw)
		if !ok {
			return "", 0, "", fmt.Errorf("無効な Chibi-TTS の声です: %q（表示される候補から選択してください）", raw)
		}
		return v.ID, speech.DefaultStyleID, v.Name, nil
	default:
		v, ok := speech.LookupOpenJTalkVoice(raw)
		if !ok {
			return "", 0, "", fmt.Errorf("無効な Open JTalk の声です: %q（表示される候補から選択してください）", raw)
		}
		return v.ID, speech.DefaultStyleID, v.Name, nil
	}
}

func (b *Bot) formatVoiceLabel(provider, voiceID string, styleID int) string {
	switch provider {
	case speech.ProviderVoicevox:
		if st, ok := b.catalog.Lookup(styleID); ok {
			return fmt.Sprintf("%s (ID: %d)", st.DisplayName(), st.ID)
		}
		return fmt.Sprintf("スタイル %d", styleID)
	case speech.ProviderChibi:
		if v, ok := speech.LookupChibiVoice(voiceID); ok {
			return v.Name
		}
		if v, ok := speech.LookupChibiVoice(speech.DefaultChibiVoiceID); ok {
			return v.Name
		}
		return voiceID
	default:
		if v, ok := speech.LookupOpenJTalkVoice(voiceID); ok {
			return v.Name
		}
		return voiceID
	}
}

func clampChoiceName(s string) string {
	if utf8.RuneCountInString(s) <= 100 {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= 100 {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func hasManageGuild(member *discord.ResolvedMember) bool {
	if member == nil {
		return false
	}
	return authz.CanManageGuildRoute(member.Permissions)
}

func (b *Bot) replyEphemeral(e *events.ApplicationCommandInteractionCreate, content string) {
	if err := e.CreateMessage(discord.NewMessageCreate().WithContent(content).WithEphemeral(true)); err != nil {
		b.logger.Debug("failed to send ephemeral reply", slog.Any("err", err))
	}
}

func (b *Bot) editDeferred(e *events.ApplicationCommandInteractionCreate, content string) {
	if _, err := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdate().WithContent(content),
	); err != nil {
		b.logger.Debug("failed to edit deferred response", slog.Any("err", err))
	}
}

func (b *Bot) editDeferredV2(e *events.ApplicationCommandInteractionCreate, components []discord.LayoutComponent) {
	if _, err := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(components...),
	); err != nil {
		b.logger.Debug("failed to edit deferred v2 response", slog.Any("err", err))
	}
}
