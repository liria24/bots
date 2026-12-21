package tts

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const ttsProfilePrefix = "tts"

const (
	errMsgGuildOnly         = "このコマンドはサーバー内でのみ利用できます。"
	errMsgManageRequired    = "⛔ サーバー既定設定の変更には「サーバー管理」権限が必要です。"
	errMsgOwnerOnly         = "⛔ このコマンドはアプリケーションオーナー専用です。"
	errMsgOwnerGuildOnly    = "⛔ このコマンドは管理サーバー専用です。"
	errMsgDictPerm          = "⛔ 辞書の編集には「サーバー管理」権限が必要です。"
	errMsgDictRegexPerm     = "⛔ 正規表現ルールの削除には「サーバー管理」権限が必要です。"
	errMsgGenericLoad       = "❌ 設定の取得に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericSave       = "❌ 設定の保存に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericDelete     = "❌ 削除に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericList       = "❌ 一覧の取得に失敗しました。時間をおいて再度お試しください。"
	errMsgGenericTelemetry  = "❌ 稼働状況の取得に失敗しました。時間をおいて再度お試しください。"
	errMsgNotConnected      = "現在ボイスチャンネルに接続していません。"
	errMsgVCControlRequired = "⛔ この操作は同じボイスチャンネルに参加しているメンバー、またはサーバー管理権限を持つメンバーのみ実行できます。"
)

func (b *Bot) canControlActiveVC(guildID, userID snowflake.ID, member *discord.ResolvedMember) bool {
	return hasManageGuild(member) || b.pipeline.IsMemberInVC(guildID, userID)
}

func buildTelemetryCommand() discord.SlashCommandCreate {
	return discord.SlashCommandCreate{
		Name:                     "telemetry",
		Description:              "TTS の稼働状況・メモリ・集計統計を表示（オーナー専用）",
		DefaultMemberPermissions: omit.NewPtr(discord.PermissionManageGuild),
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:        "window",
				Description: "表示する集計期間（既定: 現在ウィンドウ）",
				Required:    false,
				Choices: []discord.ApplicationCommandOptionChoiceString{
					{Name: "現在ウィンドウ", Value: telemetryWindowCurrent},
					{Name: "過去24時間", Value: telemetryWindow24h},
					{Name: "過去7日間", Value: telemetryWindow7d},
				},
			},
		},
	}
}

func buildOwnerSlashCommands() []discord.ApplicationCommandCreate {
	return guildguard.EnforceGuildOnlyCommands([]discord.ApplicationCommandCreate{
		buildTelemetryCommand(),
	})
}

func buildSlashCommands(includeTelemetry bool) []discord.ApplicationCommandCreate {
	minSpeed := speech.MinSpeedScale
	maxSpeed := speech.MaxSpeedScale
	minVolume := speech.MinVolumePercent
	maxVolume := speech.MaxVolumePercent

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
			Description: "読み上げをスキップ（既定: 現在の1件のみ）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{
					Name:        "all",
					Description: "待機中の読み上げもすべて消去する（既定: オフ）",
					Required:    false,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "voice",
			Description: "自分の声・速度を確認・変更（引数なしで設定カードを表示）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:         "voice",
					Description:  "声・キャラクターを検索して変更（全エンジン横断検索）",
					Required:     false,
					Autocomplete: true,
				},
				discord.ApplicationCommandOptionFloat{
					Name:        "speed",
					Description: "自分の読み上げ速度（0.50〜2.00、標準: 1.00）",
					Required:    false,
					MinValue:    &minSpeed,
					MaxValue:    &maxSpeed,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "dict",
			Description: "サーバー別の読み替え辞書を管理",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "このサーバーの読み替え辞書一覧を表示",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "add",
					Description: "単語の読み方を追加・更新",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "word",
							Description: "読み替え前の単語",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "reading",
							Description: "読み方（ひらがな・カタカナ推奨）",
							Required:    true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "remove",
					Description: "登録済みの単語を辞書から削除",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:         "word",
							Description:  "削除する単語を選択（検索可能）",
							Required:     true,
							Autocomplete: true,
						},
					},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:                     "settings",
			Description:              "サーバーの既定設定を確認・変更（サーバー管理権限が必要）",
			DefaultMemberPermissions: omit.NewPtr(discord.PermissionManageGuild),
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
					Description: "未設定ユーザーの声を初回発話時にランダムで自動割り当てする",
					Required:    false,
				},
				discord.ApplicationCommandOptionBool{
					Name:        "auto_read_text_in_voice",
					Description: "別チャンネル指定時も VC 内チャットを併読する",
					Required:    false,
				},
				discord.ApplicationCommandOptionBool{
					Name:        "vc_members_only",
					Description: "ボイスチャンネル参加中のメンバーの発言のみ読み上げる",
					Required:    false,
				},
				discord.ApplicationCommandOptionBool{
					Name:        "allow_member_dict",
					Description: "一般メンバーにも通常単語の辞書追加・削除を許可する",
					Required:    false,
				},
			},
		},
		guildprofile.BuildCommand(),
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "使い方・コマンド一覧・ライセンス表記を表示",
		},
	}
	if includeTelemetry {
		cmds = append(cmds, buildTelemetryCommand())
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
}

func (b *Bot) handleCommand(e *events.ApplicationCommandInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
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
	case "leave", "skip":
		b.handleSimpleCommand(e, data, data.CommandName())
	case "voice":
		b.handleVoiceCommand(e, data)
	case "dict":
		b.handleDictCommand(e, data)
	case "settings":
		b.handleSettingsCommand(e, data)
	case "profile":
		b.handleProfileCommand(e)
	case "telemetry":
		b.handleTelemetryCommand(e, data)
	case "help":
		_ = e.CreateMessage(buildHelpMessage(botAvatarURL(e.Client()), b.isOwner(e.User().ID)))
	}
}

func (b *Bot) handleProfileCommand(e *events.ApplicationCommandInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyEphemeral(e, "⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。")
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(
		guildprofile.BuildCard(ttsProfilePrefix, "TTS 読み上げ", botAvatarURL(e.Client()), b.buildAutoBio(), ttsAccentColor, "")...,
	).WithEphemeral(true))
}

func (b *Bot) buildAutoBio() string {
	return guildprofile.ClampBio("Discord ボイスチャンネル読み上げ Bot（Open JTalk / Chibi-TTS / VOICEVOX）\n/join で接続・/voice で声設定・/dict で読み替え辞書・/help で一覧")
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

	panelPosted := make(chan struct{})
	if err := b.pipeline.Join(context.Background(), guildID, vcID, textChID, initialMembers, func(openErr error) {
		if openErr == nil {
			return
		}
		b.logger.Error("async voice open failed", slog.String("guild_id", guildID.String()), slog.Any("err", openErr))
		<-panelPosted
		uCtx, uCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer uCancel()
		errCard := []discord.LayoutComponent{
			discord.NewContainer(
				discord.NewTextDisplay("### ❌ ボイスチャンネルへの接続に失敗しました"),
				discord.NewTextDisplay(fmt.Sprintf("対象チャンネル: <#%d>\n接続権限や人数制限をご確認のうえ、もう一度 `/join` を実行してください。", vcID)),
			).WithAccentColor(0xEF4444),
		}
		if _, uErr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(errCard...),
			rest.WithCtx(uCtx),
		); uErr != nil {
			b.logger.Warn("failed to update /join panel after open failure", slog.String("guild_id", guildID.String()), slog.Any("err", uErr))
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
	close(panelPosted)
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
		skipAll, _ := data.OptBool("all")
		if skipAll {
			if !b.pipeline.Skip(guildID) {
				b.editDeferred(e, errMsgNotConnected)
				return
			}
			b.editDeferred(e, "⏭️ 現在の読み上げと待機キューをすべてスキップしました。")
			return
		}
		if !b.pipeline.SkipCurrent(guildID) {
			b.editDeferred(e, errMsgNotConnected)
			return
		}
		b.editDeferred(e, "⏭️ 現在再生中の読み上げをスキップしました。")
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

func isFiniteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func validateVoiceSetParams(provider string, pitchOpt *float64, alphaOpt *float64) (float64, *float64, error) {
	if pitchOpt != nil && !isFiniteFloat(*pitchOpt) {
		return 0, nil, fmt.Errorf("声の高さには有限の数値を指定してください。")
	}
	if alphaOpt != nil && !isFiniteFloat(*alphaOpt) {
		return 0, nil, fmt.Errorf("声質・声の太さには有限の数値を指定してください。")
	}
	pitch := 0.0
	switch provider {
	case speech.ProviderVoicevox:
		if alphaOpt != nil {
			return 0, nil, fmt.Errorf("声質・声の太さ（`alpha`）は Open JTalk 専用の設定です（VOICEVOX では指定できません）。")
		}
		if pitchOpt != nil {
			if *pitchOpt < speech.MinVoicevoxPitch || *pitchOpt > speech.MaxVoicevoxPitch {
				return 0, nil, fmt.Errorf("VOICEVOX の声の高さは `%.2f` 〜 `+%.2f` の範囲で指定してください（指定値: `%.2f`）。",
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
				return 0, nil, fmt.Errorf("Chibi-TTS の声の高さは `%.1f` 〜 `+%.1f` の範囲で指定してください（指定値: `%.2f`）。",
					speech.MinChibiPitch, speech.MaxChibiPitch, *pitchOpt)
			}
			pitch = *pitchOpt
		}
		return pitch, nil, nil
	}

	if pitchOpt != nil {
		if *pitchOpt < speech.MinOpenJTalkPitch || *pitchOpt > speech.MaxOpenJTalkPitch {
			return 0, nil, fmt.Errorf("Open JTalk の声の高さは `%.1f` 〜 `+%.1f` の範囲で指定してください（指定値: `%.2f`）。",
				speech.MinOpenJTalkPitch, speech.MaxOpenJTalkPitch, *pitchOpt)
		}
		pitch = *pitchOpt
	}
	var alphaPtr *float64
	if alphaOpt != nil {
		if *alphaOpt < speech.MinOpenJTalkAlpha || *alphaOpt > speech.MaxOpenJTalkAlpha {
			return 0, nil, fmt.Errorf("Open JTalk の声質・声の太さは `%.2f` 〜 `%.2f` の範囲で指定してください（指定値: `%.3f`）。",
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

	guildID := e.GuildID().String()
	userID := e.User().ID.String()
	avatarURL := e.User().EffectiveAvatarURL()

	var voiceOpt *string
	if v, ok := data.OptString("voice"); ok && strings.TrimSpace(v) != "" {
		tv := strings.TrimSpace(v)
		voiceOpt = &tv
	}
	var speedOpt *float64
	if s, ok := data.OptFloat("speed"); ok {
		sv := s
		speedOpt = &sv
	}

	if voiceOpt == nil && speedOpt == nil {
		req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
		if err != nil {
			b.logger.Error("failed to load user voice pref", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericLoad)
			return
		}
		b.editDeferredV2(e, b.buildVoiceCardForRequest(req, guildCfg, source, avatarURL, ""))
		return
	}

	req, guildCfg, source, notice, err := b.patchUserVoice(ctx, guildID, userID, voiceOpt, speedOpt)
	if err != nil {
		b.editDeferred(e, err.Error())
		return
	}
	b.editDeferredV2(e, b.buildVoiceCardForRequest(req, guildCfg, source, avatarURL, notice))
}

func (b *Bot) patchUserVoice(ctx context.Context, guildID, userID string, voiceOpt *string, speedOpt *float64) (speech.SynthesisRequest, store.TTSGuildSettings, string, string, error) {
	req, origCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil {
		b.logger.Error("failed to load user voice pref for patch", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", fmt.Errorf("%s", errMsgGenericLoad)
	}

	prefGuildID := ""
	scopeLabel := "全サーバー共通"
	if source == "guild_override" {
		prefGuildID = guildID
		scopeLabel = "このサーバー限定"
	}

	next := store.TTSUserPref{
		GuildID:    prefGuildID,
		UserID:     userID,
		Provider:   req.Provider,
		VoiceID:    req.VoiceID,
		StyleID:    req.StyleID,
		SpeedScale: req.SpeedScale,
		PitchScale: req.PitchScale,
		AlphaScale: req.AlphaScale,
		IsAuto:     false,
	}

	var parts []string
	if voiceOpt != nil {
		provider, voiceID, styleID, label, parseErr := b.parseCrossEngineVoiceSelection(*voiceOpt)
		if parseErr != nil {
			return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", fmt.Errorf("⚠️ %s", parseErr.Error())
		}
		if provider != req.Provider {
			normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
			next.PitchScale = speech.DenormalizePitchFromScale(provider, normPitch)
			if provider != speech.ProviderOpenJTalk {
				next.AlphaScale = nil
			}
		}
		next.Provider = provider
		next.VoiceID = voiceID
		next.StyleID = styleID
		parts = append(parts, fmt.Sprintf("声: **%s**（`%s`）", label, formatProviderName(provider)))
	}
	if speedOpt != nil {
		if !isFiniteFloat(*speedOpt) || *speedOpt < speech.MinSpeedScale || *speedOpt > speech.MaxSpeedScale {
			return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", fmt.Errorf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の範囲で指定してください。", speech.MinSpeedScale, speech.MaxSpeedScale)
		}
		next.SpeedScale = *speedOpt
		parts = append(parts, fmt.Sprintf("速度: `%.2fx`", next.SpeedScale))
	}

	if err := b.store.UpsertTTSUserPref(ctx, next); err != nil {
		b.logger.Error("failed to save user voice pref", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", fmt.Errorf("%s", errMsgGenericSave)
	}
	b.invalidateUserPref(prefGuildID, userID)

	updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil {
		b.logger.Warn("failed to reload user voice pref after patch", slog.String("guild_id", guildID), slog.String("user_id", userID), slog.Any("err", err))
		guildCfg = origCfg
		updatedReq = speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      next.Provider,
			VoiceID:       next.VoiceID,
			StyleID:       next.StyleID,
			SpeedScale:    next.SpeedScale,
			PitchScale:    next.PitchScale,
			AlphaScale:    next.AlphaScale,
			VolumePercent: origCfg.VolumePercent,
		})
		newSource = source
	}
	notice := fmt.Sprintf("✅ ボイス設定を更新しました（%s）: %s", scopeLabel, strings.Join(parts, " / "))
	return updatedReq, guildCfg, newSource, notice, nil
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
	vcOnlyOpt, hasVCOnly := data.OptBool("vc_members_only")
	allowMemberDictOpt, hasAllowMemberDict := data.OptBool("allow_member_dict")
	hasAnyUpdate := hasProv || hasVoice || hasSpeed || hasVol || hasAutoAssign || hasAutoRead || hasVCOnly || hasAllowMemberDict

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
		if !isFiniteFloat(speedOpt) || speedOpt < speech.MinSpeedScale || speedOpt > speech.MaxSpeedScale {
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
	if hasVCOnly {
		cfg.ReadVCMembersOnly = vcOnlyOpt
	}
	if hasAllowMemberDict {
		cfg.AllowMemberDict = allowMemberDictOpt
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

	guildCfg := b.defaultGuildSettings(guildID)
	if b.store != nil {
		if loaded, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildID); err == nil {
			guildCfg = loaded
		} else {
			b.logger.Error("failed to load guild settings for /dict", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericLoad)
			return
		}
	}
	canEditDict := canManage || guildCfg.AllowMemberDict

	switch sub {
	case "add":
		if !canEditDict {
			b.editDeferred(e, errMsgDictPerm)
			return
		}
		word := strings.TrimSpace(data.String("word"))
		reading := data.String("reading")
		priority := 100
		if existing, err := b.store.ListTTSDictEntries(ctx, guildID); err == nil {
			for _, ent := range existing {
				if !ent.IsRegex && ent.Pattern == word {
					priority = ent.Priority
					break
				}
			}
		}

		saved, err := b.saveDictEntry(ctx, guildID, userID, word, reading, false, priority)
		if err != nil {
			b.editDeferred(e, err.Error())
			return
		}
		b.editDeferred(e, fmt.Sprintf(
			"✅ 辞書に登録しました（ID: `#%d`）\n`%s` → `%s`",
			saved.EntryID, saved.Pattern, saved.Replacement,
		))

	case "remove":
		if !canEditDict {
			b.editDeferred(e, errMsgDictPerm)
			return
		}
		rawTarget := strings.TrimSpace(data.String("word"))
		entries, err := b.store.ListTTSDictEntries(ctx, guildID)
		if err != nil {
			b.logger.Error("failed to list dict entries for remove", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericList)
			return
		}
		target, errMsg := b.resolveDictRemovalTarget(entries, rawTarget, canManage)
		if errMsg != "" {
			b.editDeferred(e, errMsg)
			return
		}
		if target == nil {
			b.editDeferred(e, fmt.Sprintf("⚠️ 該当する辞書エントリが見つかりませんでした: `%s`", rawTarget))
			return
		}
		removed, found, err := b.removeDictEntry(ctx, guildID, target.EntryID)
		if err != nil {
			b.logger.Error("failed to delete dict entry", slog.String("guild_id", guildID), slog.Int64("entry_id", target.EntryID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericDelete)
			return
		}
		if !found {
			b.editDeferred(e, fmt.Sprintf("⚠️ 該当する辞書エントリが見つかりませんでした: `%s`", rawTarget))
			return
		}
		if removed != nil {
			b.editDeferred(e, fmt.Sprintf("🗑️ 辞書エントリ `#%d`（`%s` → `%s`）を削除しました。", removed.EntryID, removed.Pattern, removed.Replacement))
			return
		}
		b.editDeferred(e, fmt.Sprintf("🗑️ 辞書エントリ `#%d` を削除しました。", target.EntryID))

	case "list":
		entries, err := b.store.ListTTSDictEntries(ctx, guildID)
		if err != nil {
			b.logger.Error("failed to list dict entries", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, errMsgGenericList)
			return
		}
		b.editDeferredV2(e, buildDictListComponents(entries, 0, canManage, guildCfg.AllowMemberDict, ""))

	default:
		b.editDeferred(e, "⚠️ 未対応のサブコマンドです。")
	}
}

func (b *Bot) resolveDictRemovalTarget(entries []store.TTSDictEntry, raw string, canManage bool) (*store.TTSDictEntry, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "⚠️ 削除する単語または ID を指定してください。"
	}
	idCandidate := strings.TrimPrefix(trimmed, "#")
	if id, err := strconv.ParseInt(idCandidate, 10, 64); err == nil && id >= 1 {
		for i := range entries {
			if entries[i].EntryID == id {
				if entries[i].IsRegex && !canManage {
					return nil, errMsgDictRegexPerm
				}
				cp := entries[i]
				return &cp, ""
			}
		}
	}

	var plainMatch *store.TTSDictEntry
	var regexMatch *store.TTSDictEntry
	for i := range entries {
		if entries[i].Pattern == trimmed {
			if !entries[i].IsRegex && plainMatch == nil {
				cp := entries[i]
				plainMatch = &cp
			} else if entries[i].IsRegex && regexMatch == nil {
				cp := entries[i]
				regexMatch = &cp
			}
		}
	}
	if plainMatch != nil {
		return plainMatch, ""
	}
	if regexMatch != nil {
		if !canManage {
			return nil, errMsgDictRegexPerm
		}
		return regexMatch, ""
	}
	return nil, ""
}

func (b *Bot) handleTelemetryCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if !b.isOwner(e.User().ID) {
		b.replyEphemeral(e, errMsgOwnerOnly)
		return
	}
	if b.cfg.OwnerGuildID != 0 && *e.GuildID() != b.cfg.OwnerGuildID {
		b.replyEphemeral(e, errMsgOwnerGuildOnly)
		return
	}
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	window := telemetryWindowCurrent
	if w, ok := data.OptString("window"); ok {
		window = normalizeTelemetryWindow(w)
	}
	snap, err := b.SampleAndTelemetrySnapshot(ctx)
	if err != nil {
		b.logger.Error("failed to load telemetry snapshot", slog.Any("err", err))
		b.editDeferred(e, errMsgGenericTelemetry)
		return
	}
	b.editDeferredV2(e, buildTelemetryCardComponents(snap, window, botAvatarURL(e.Client())))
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

func encodeCrossEngineVoiceValue(provider, voiceID string, styleID int) string {
	if provider == speech.ProviderVoicevox {
		return fmt.Sprintf("%s:%d", speech.ProviderVoicevox, styleID)
	}
	return fmt.Sprintf("%s:%s", provider, voiceID)
}

func (b *Bot) searchCrossEngineVoices(query string, limit int) []discord.AutocompleteChoice {
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	q := strings.ToLower(strings.TrimSpace(query))

	type scoredChoice struct {
		score  int
		choice discord.AutocompleteChoiceString
	}

	if q == "" {
		out := make([]discord.AutocompleteChoice, 0, limit)
		groups := b.catalog.Speakers()
		vvLimit := min(13, len(groups))
		for i := 0; i < vvLimit && len(out) < limit; i++ {
			st := groups[i].PreferredStyle()
			out = append(out, discord.AutocompleteChoiceString{
				Name:  clampChoiceName(fmt.Sprintf("%s — %s", st.DisplayName(), formatProviderName(speech.ProviderVoicevox))),
				Value: encodeCrossEngineVoiceValue(speech.ProviderVoicevox, "", st.ID),
			})
		}
		for _, v := range speech.ChibiVoices() {
			if len(out) >= limit {
				break
			}
			out = append(out, discord.AutocompleteChoiceString{
				Name:  clampChoiceName(fmt.Sprintf("%s — %s", v.Name, formatProviderName(speech.ProviderChibi))),
				Value: encodeCrossEngineVoiceValue(speech.ProviderChibi, v.ID, 0),
			})
		}
		for _, v := range speech.OpenJTalkVoices() {
			if len(out) >= limit {
				break
			}
			out = append(out, discord.AutocompleteChoiceString{
				Name:  clampChoiceName(fmt.Sprintf("%s — %s", v.Name, formatProviderName(speech.ProviderOpenJTalk))),
				Value: encodeCrossEngineVoiceValue(speech.ProviderOpenJTalk, v.ID, 0),
			})
		}
		return out
	}

	var prefixMatches []scoredChoice
	var otherMatches []scoredChoice

	addMatch := func(displayName, idStr, provider, value string) {
		provLabel := formatProviderName(provider)
		hayName := strings.ToLower(displayName)
		hayID := strings.ToLower(idStr)
		hayProv := strings.ToLower(provLabel)
		hayProvRaw := strings.ToLower(provider)
		if !strings.Contains(hayName, q) && !strings.Contains(hayID, q) && !strings.Contains(hayProv, q) && !strings.Contains(hayProvRaw, q) {
			return
		}
		item := scoredChoice{
			choice: discord.AutocompleteChoiceString{
				Name:  clampChoiceName(fmt.Sprintf("%s — %s", displayName, provLabel)),
				Value: value,
			},
		}
		if strings.HasPrefix(hayName, q) || strings.HasPrefix(hayID, q) {
			prefixMatches = append(prefixMatches, item)
		} else {
			otherMatches = append(otherMatches, item)
		}
	}

	for _, st := range b.catalog.All() {
		addMatch(st.DisplayName(), strconv.Itoa(st.ID), speech.ProviderVoicevox, encodeCrossEngineVoiceValue(speech.ProviderVoicevox, "", st.ID))
	}
	for _, v := range speech.ChibiVoices() {
		addMatch(v.Name, v.ID, speech.ProviderChibi, encodeCrossEngineVoiceValue(speech.ProviderChibi, v.ID, 0))
	}
	for _, v := range speech.OpenJTalkVoices() {
		addMatch(v.Name, v.ID, speech.ProviderOpenJTalk, encodeCrossEngineVoiceValue(speech.ProviderOpenJTalk, v.ID, 0))
	}

	out := make([]discord.AutocompleteChoice, 0, min(limit, len(prefixMatches)+len(otherMatches)))
	for _, sc := range prefixMatches {
		if len(out) >= limit {
			return out
		}
		out = append(out, sc.choice)
	}
	for _, sc := range otherMatches {
		if len(out) >= limit {
			return out
		}
		out = append(out, sc.choice)
	}
	return out
}

func (b *Bot) parseCrossEngineVoiceSelection(raw string) (provider, voiceID string, styleID int, label string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", 0, "", fmt.Errorf("声またはスタイルを入力してください。")
	}

	// 1. Explicit "<provider>:<id>" value produced by cross-engine autocomplete.
	if idx := strings.IndexByte(trimmed, ':'); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(trimmed[:idx]))
		rest := strings.TrimSpace(trimmed[idx+1:])
		if isValidProvider(prefix) {
			vID, sID, lbl, parseErr := b.parseVoiceSelection(prefix, rest)
			if parseErr != nil {
				return "", "", 0, "", parseErr
			}
			return prefix, vID, sID, lbl, nil
		}
	}

	// 2. Strip optional " — <Provider>" suffix if pasted verbatim.
	clean := trimmed
	if sepIdx := strings.Index(clean, " — "); sepIdx > 0 {
		clean = strings.TrimSpace(clean[:sepIdx])
	}

	// 3. Exact Chibi-TTS / Open JTalk ID or display name.
	if v, ok := speech.LookupChibiVoice(clean); ok {
		return speech.ProviderChibi, v.ID, speech.DefaultStyleID, v.Name, nil
	}
	if v, ok := speech.LookupOpenJTalkVoice(clean); ok {
		return speech.ProviderOpenJTalk, v.ID, speech.DefaultStyleID, v.Name, nil
	}
	for _, v := range speech.ChibiVoices() {
		if strings.EqualFold(v.Name, clean) {
			return speech.ProviderChibi, v.ID, speech.DefaultStyleID, v.Name, nil
		}
	}
	for _, v := range speech.OpenJTalkVoices() {
		if strings.EqualFold(v.Name, clean) {
			return speech.ProviderOpenJTalk, v.ID, speech.DefaultStyleID, v.Name, nil
		}
	}

	// 4. VOICEVOX exact display name, speaker name (preferred style), or numeric style ID.
	for _, st := range b.catalog.All() {
		if strings.EqualFold(st.DisplayName(), clean) {
			return speech.ProviderVoicevox, "", st.ID, st.DisplayName(), nil
		}
	}
	for _, grp := range b.catalog.Speakers() {
		if strings.EqualFold(grp.SpeakerName, clean) {
			st := grp.PreferredStyle()
			return speech.ProviderVoicevox, "", st.ID, st.DisplayName(), nil
		}
	}
	if id, convErr := strconv.Atoi(clean); convErr == nil && id >= 0 {
		_, sID, lbl, parseErr := b.parseVoiceSelection(speech.ProviderVoicevox, clean)
		if parseErr != nil {
			return "", "", 0, "", parseErr
		}
		return speech.ProviderVoicevox, "", sID, lbl, nil
	}

	return "", "", 0, "", fmt.Errorf("一致する声が見つかりませんでした: %q（表示される候補から選択してください）", trimmed)
}

func (b *Bot) onAutocomplete(e *events.AutocompleteInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		return
	}
	data := e.Data
	focused := data.Focused()
	query := strings.TrimSpace(focused.String())

	switch data.CommandName {
	case "voice":
		if focused.Name != "voice" {
			return
		}
		_ = e.AutocompleteResult(b.searchCrossEngineVoices(query, 25))

	case "settings":
		if focused.Name != "voice" {
			return
		}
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

	case "dict":
		if data.SubCommandName == nil || *data.SubCommandName != "remove" || focused.Name != "word" {
			return
		}
		if e.GuildID() == nil || b.store == nil {
			return
		}
		guildID := e.GuildID().String()
		canManage := hasManageGuild(e.Member())
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cfg, cfgErr := b.settingsCache.GetGuildSettings(ctx, b.store, guildID)
		if cfgErr == nil && !canManage && !cfg.AllowMemberDict {
			cancel()
			_ = e.AutocompleteResult(nil)
			return
		}
		entries, err := b.store.ListTTSDictEntries(ctx, guildID)
		cancel()
		if err != nil {
			_ = e.AutocompleteResult(nil)
			return
		}
		q := strings.ToLower(query)
		choices := make([]discord.AutocompleteChoice, 0, min(25, len(entries)))
		for _, ent := range entries {
			if ent.IsRegex && !canManage {
				continue
			}
			idStr := "#" + strconv.FormatInt(ent.EntryID, 10)
			if q != "" &&
				!strings.Contains(strings.ToLower(ent.Pattern), q) &&
				!strings.Contains(strings.ToLower(ent.Replacement), q) &&
				!strings.Contains(idStr, q) {
				continue
			}
			prefix := ""
			if ent.IsRegex {
				prefix = "[正規表現] "
			}
			choices = append(choices, discord.AutocompleteChoiceString{
				Name:  clampChoiceName(prefix + fmt.Sprintf("%s → %s (%s)", ent.Pattern, ent.Replacement, idStr)),
				Value: strconv.FormatInt(ent.EntryID, 10),
			})
			if len(choices) >= 25 {
				break
			}
		}
		_ = e.AutocompleteResult(choices)
	}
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
