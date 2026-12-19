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
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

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
		{Name: "Open JTalk（内蔵・低遅延・$0）", Value: speech.ProviderOpenJTalk},
		{Name: "VOICEVOX（voicevox-go）", Value: speech.ProviderVoicevox},
	}

	cmds := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "join",
			Description: "現在参加中のボイスチャンネルへ接続し、テキストチャットを読み上げます",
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
			Description: "ボイスチャンネルから切断します",
		},
		discord.SlashCommandCreate{
			Name:        "skip",
			Description: "現在再生中・待機中の読み上げをスキップします",
		},
		discord.SlashCommandCreate{
			Name:        "speed",
			Description: "サーバー既定の読み上げ速度を変更します (0.5〜2.0)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionFloat{
					Name:        "rate",
					Description: "速度倍率 (0.5〜2.0)",
					Required:    true,
					MinValue:    &minSpeed,
					MaxValue:    &maxSpeed,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "volume",
			Description: "このサーバーの読み上げ音量を変更します (10%〜200%、標準100%)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "percent",
					Description: "音量パーセント (10〜200、標準: 100)",
					Required:    true,
					MinValue:    &minVolume,
					MaxValue:    &maxVolume,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "tts",
			Description: "個人ボイス・サーバー既定エンジン・辞書設定を行います",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommandGroup{
					Name:        "voice",
					Description: "自分の読み上げボイス設定を管理します",
					Options: []discord.ApplicationCommandOptionSubCommand{
						{
							Name:        "set",
							Description: "自分のエンジン・声種・話速・ピッチを設定します",
							Options: []discord.ApplicationCommandOption{
								discord.ApplicationCommandOptionString{
									Name:        "provider",
									Description: "読み上げエンジン",
									Required:    true,
									Choices:     providerChoices,
								},
								discord.ApplicationCommandOptionString{
									Name:         "voice",
									Description:  "声種 / スタイル（オートコンプリート対応）",
									Required:     true,
									Autocomplete: true,
								},
								discord.ApplicationCommandOptionFloat{
									Name:        "speed",
									Description: "話速 (0.50〜2.00、既定: 1.00)",
									Required:    false,
									MinValue:    &minSpeed,
									MaxValue:    &maxSpeed,
								},
								discord.ApplicationCommandOptionFloat{
									Name:        "pitch",
									Description: "ピッチ（Open JTalk: -12〜+12半音 / VOICEVOX: -0.15〜+0.15）",
									Required:    false,
									MinValue:    &minPitch,
									MaxValue:    &maxPitch,
								},
								discord.ApplicationCommandOptionFloat{
									Name:        "alpha",
									Description: "声道長オールパス値（Open JTalk のみ: 0.40〜0.70）",
									Required:    false,
									MinValue:    &minAlpha,
									MaxValue:    &maxAlpha,
								},
								discord.ApplicationCommandOptionString{
									Name:        "scope",
									Description: "保存範囲（既定: global）",
									Required:    false,
									Choices: []discord.ApplicationCommandOptionChoiceString{
										{Name: "全サーバー共通 (global)", Value: "global"},
										{Name: "このサーバー限定 (guild)", Value: "guild"},
									},
								},
							},
						},
						{
							Name:        "reset",
							Description: "自分のボイス設定をサーバー既定に戻します",
							Options: []discord.ApplicationCommandOption{
								discord.ApplicationCommandOptionString{
									Name:        "scope",
									Description: "削除範囲（既定: all）",
									Required:    false,
									Choices: []discord.ApplicationCommandOptionChoiceString{
										{Name: "すべて（サーバー限定＋全サーバー共通）", Value: "all"},
										{Name: "このサーバー限定のみ", Value: "guild"},
										{Name: "全サーバー共通のみ", Value: "global"},
									},
								},
							},
						},
						{
							Name:        "show",
							Description: "現在有効な自分のボイス設定を表示します",
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "guild-default",
					Description: "サーバー既定の TTS 設定を変更します（ManageGuild 限定）",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "provider",
							Description: "既定エンジン",
							Required:    false,
							Choices:     providerChoices,
						},
						discord.ApplicationCommandOptionString{
							Name:         "voice",
							Description:  "既定声種 / スタイル（オートコンプリート対応）",
							Required:     false,
							Autocomplete: true,
						},
						discord.ApplicationCommandOptionFloat{
							Name:        "speed",
							Description: "既定話速 (0.50〜2.00)",
							Required:    false,
							MinValue:    &minSpeed,
							MaxValue:    &maxSpeed,
						},
						discord.ApplicationCommandOptionInt{
							Name:        "volume",
							Description: "サーバー音量 (10〜200%、標準: 100%)",
							Required:    false,
							MinValue:    &minVolume,
							MaxValue:    &maxVolume,
						},
						discord.ApplicationCommandOptionBool{
							Name:        "auto_assign",
							Description: "未設定ユーザーの Open JTalk 声種・微細ピッチを UserID で自動分散するか",
							Required:    false,
						},
						discord.ApplicationCommandOptionBool{
							Name:        "auto_read_text_in_voice",
							Description: "text_channel 明示指定時も VC 内蔵チャットを併読するか",
							Required:    false,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommandGroup{
					Name:        "dict",
					Description: "サーバー別の読み替え辞書を管理します",
					Options: []discord.ApplicationCommandOptionSubCommand{
						{
							Name:        "add",
							Description: "読み替えルールを追加／更新します（ManageGuild 限定）",
							Options: []discord.ApplicationCommandOption{
								discord.ApplicationCommandOptionString{
									Name:        "pattern",
									Description: "置換元（単語または RE2 正規表現）",
									Required:    true,
								},
								discord.ApplicationCommandOptionString{
									Name:        "replacement",
									Description: "読み替え後の文字列",
									Required:    true,
								},
								discord.ApplicationCommandOptionBool{
									Name:        "is_regex",
									Description: "RE2 正規表現として扱うか（既定: false）",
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
						{
							Name:        "remove",
							Description: "辞書エントリを ID 指定で削除します（ManageGuild 限定）",
							Options: []discord.ApplicationCommandOption{
								discord.ApplicationCommandOptionInt{
									Name:        "id",
									Description: "削除するエントリ ID（/tts dict list で確認）",
									Required:    true,
									MinValue:    &minDictID,
								},
							},
						},
						{
							Name:        "list",
							Description: "このサーバーの辞書エントリ一覧を表示します",
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "help",
					Description: "コマンド一覧および OSS ライセンス表記を表示します",
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "TTS Bot のコマンド一覧および OSS ライセンス表記を表示します",
		},
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
}

func buildHelpEmbed() discord.Embed {
	return discord.NewEmbed().
		WithTitle("🗣️ TTS Voice Reader Help").
		WithDescription("内蔵 Open JTalk（Mei / Takumi / ATR503 全10声種）＋ オンデマンド内蔵 `voicevox-go`（UNIX ドメインソケット子プロセス）マルチエンジン対応 DAVE E2EE 読み上げ Bot").
		WithColor(0x22C55E).
		AddField("基本操作", "`/join [text_channel]` 参加中の VC へ接続（実行者のボイスのみ先行予熱）\n`/leave` 切断（全 VC 退出後に VOICEVOX 子プロセスを停止しメモリを 0 MB 化）\n`/skip` 再生中・待機中キューをスキップ", false).
		AddField("個人ボイス設定", "`/tts voice set` 自分のエンジン・声種（オートコンプリート対応）・話速・ピッチ・声道長を設定\n`/tts voice reset` サーバー既定に戻す\n`/tts voice show` 現在の有効設定を確認", false).
		AddField("サーバー設定・辞書", "`/tts guild-default` 既定エンジン・声種・自動分散・VC 内蔵チャット併読を管理（ManageGuild）\n`/speed` サーバー既定話速 / `/volume` サーバー音量（10〜200%、標準100%）\n`/tts dict add|remove|list` ギルド別読み替え辞書（単語 / RE2 正規表現）", false).
		AddField("ライセンス表記（OSS Credits）",
			"• **Open JTalk / hts_engine / NAIST-jdic / nitech_jp_atr503_m001**: Nagoya Institute of Technology & Nara Institute of Science and Technology (Modified BSD License)\n"+
				"• **HTS Voice \"Mei\" & \"Takumi\"**: Copyright (c) 2009-2018 MMDAgent Project Team, Nagoya Institute of Technology — **CC BY 3.0** (https://creativecommons.org/licenses/by/3.0/)\n"+
				"• **VOICEVOX (`voicevox-go` / `voicevox_core` / `voicevox_onnxruntime` / `0.vvm`)**: 各キャラクター利用規約に基づきクレジット表記（例: `VOICEVOX:ずんだもん`）をご利用ください。詳細通知はコンテナ内 `/usr/share/licenses/bots/voicevox-go/` を参照してください。",
			false)
}

func (b *Bot) handleCommand(e *events.ApplicationCommandInteractionCreate) {
	if err := b.guard.CheckInteraction(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("このボットは許可されたサーバー内でのみ利用できます。").WithEphemeral(true))
		return
	}
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}

	switch data.CommandName() {
	case "join", "leave", "skip", "speed", "volume":
		b.handleTTSCommand(e, data, data.CommandName())
	case "tts":
		b.handleTTSGroupCommand(e, data)
	case "help":
		_ = e.CreateMessage(discord.NewMessageCreate().WithEmbeds(buildHelpEmbed()).WithEphemeral(true))
	}
}

func (b *Bot) handleTTSCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData, action string) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := *e.GuildID()

	switch action {
	case "join":
		vs, ok := e.Client().Caches.VoiceState(guildID, e.User().ID)
		if !ok || vs.ChannelID == nil || *vs.ChannelID == 0 {
			b.editDeferred(e, "⚠️ 先にボイスチャンネルへ参加してから `/join` を実行してください。")
			return
		}
		vcID := *vs.ChannelID
		if ch, found := e.Client().Caches.Channel(vcID); found && ch.Type() == discord.ChannelTypeGuildStageVoice {
			b.editDeferred(e, "⚠️ ステージチャンネルは非 E2EE かつ Speaker 昇格が必要なため読み上げ対象外です。通常のボイスチャンネルをご利用ください。")
			return
		}

		textChID := e.Channel().ID()
		if optCh, ok := data.OptChannel("text_channel"); ok {
			if optCh.Type == discord.ChannelTypeGuildStageVoice {
				b.editDeferred(e, "⚠️ ステージチャンネルは選択できません。")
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
			b.editDeferred(e, fmt.Sprintf("❌ ボイス接続の開始に失敗しました: %v", err))
			return
		}
		if cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String()); err == nil {
			b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
		} else {
			b.pipeline.SetAutoReadVCChat(guildID, false)
		}
		// Trigger caller-only prewarm ONLY after Join succeeds (Open JTalk callers never wake voicevox-go).
		b.handleJoinPrewarm(guildID, e.User().ID)
		b.editDeferred(e, fmt.Sprintf("🔊 <#%s> へ接続します（読み上げ対象: <#%s>）。", vcID.String(), textChID.String()))

	case "leave":
		if !b.pipeline.Leave(ctx, guildID) {
			if b.store != nil {
				_ = b.store.DeleteTTSActiveSession(ctx, guildID.String())
			}
			b.editDeferred(e, "現在ボイスチャンネルに接続していません。")
			return
		}
		if b.store != nil {
			_ = b.store.DeleteTTSActiveSession(ctx, guildID.String())
		}
		b.editDeferred(e, "👋 ボイスチャンネルから切断しました。")

	case "skip":
		if !b.pipeline.Skip(guildID) {
			b.editDeferred(e, "現在ボイスチャンネルに接続していません。")
			return
		}
		b.editDeferred(e, "⏭️ 現在の読み上げと待機キューをスキップしました。")

	case "speed":
		rate := data.Float("rate")
		if rate < speech.MinSpeedScale || rate > speech.MaxSpeedScale {
			b.editDeferred(e, fmt.Sprintf("⚠️ 速度は `%.1f` 〜 `%.1f` の範囲で指定してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
			return
		}
		cfg.SpeedScale = rate
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の保存に失敗しました: %v", err))
			return
		}
		b.editDeferred(e, fmt.Sprintf("✅ サーバー既定の読み上げ速度を `%.2fx` に設定しました。", rate))

	case "volume":
		percent := data.Int("percent")
		if percent < speech.MinVolumePercent || percent > speech.MaxVolumePercent {
			b.editDeferred(e, fmt.Sprintf("⚠️ 音量は `%d` 〜 `%d` (%%) の範囲で指定してください。", speech.MinVolumePercent, speech.MaxVolumePercent))
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
			return
		}
		cfg.VolumePercent = percent
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の保存に失敗しました: %v", err))
			return
		}
		b.editDeferred(e, fmt.Sprintf("🔊 このサーバーの読み上げ音量を `%d%%` に設定しました（標準: 100%%）。", percent))
	}
}

func (b *Bot) handleTTSGroupCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	group := ""
	if data.SubCommandGroupName != nil {
		group = *data.SubCommandGroupName
	}
	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}

	if group == "" && sub == "help" {
		_ = e.CreateMessage(discord.NewMessageCreate().WithEmbeds(buildHelpEmbed()).WithEphemeral(true))
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := e.GuildID().String()
	userID := e.User().ID.String()

	switch group {
	case "voice":
		b.handleVoiceSubcommand(ctx, e, data, sub, guildID, userID)
	case "dict":
		b.handleDictSubcommand(ctx, e, data, sub, guildID, userID)
	default:
		if sub == "guild-default" {
			b.handleGuildDefaultSubcommand(ctx, e, data, guildID)
			return
		}
		b.editDeferred(e, "⚠️ 未対応のサブコマンドです。")
	}
}

func validateVoiceSetParams(provider string, pitchOpt *float64, alphaOpt *float64) (float64, *float64, error) {
	pitch := 0.0
	if provider == speech.ProviderVoicevox {
		if alphaOpt != nil {
			return 0, nil, fmt.Errorf("`alpha`（声道長）は Open JTalk 専用のオプションです（VOICEVOX では指定できません）")
		}
		if pitchOpt != nil {
			if *pitchOpt < speech.MinVoicevoxPitch || *pitchOpt > speech.MaxVoicevoxPitch {
				return 0, nil, fmt.Errorf("VOICEVOX の `pitch` は `%.2f` 〜 `+%.2f` の範囲で指定してください（指定値: `%.2f`）",
					speech.MinVoicevoxPitch, speech.MaxVoicevoxPitch, *pitchOpt)
			}
			pitch = *pitchOpt
		}
		return pitch, nil, nil
	}

	if pitchOpt != nil {
		if *pitchOpt < speech.MinOpenJTalkPitch || *pitchOpt > speech.MaxOpenJTalkPitch {
			return 0, nil, fmt.Errorf("Open JTalk の `pitch` は `%.1f` 〜 `+%.1f` 半音の範囲で指定してください（指定値: `%.2f`）",
				speech.MinOpenJTalkPitch, speech.MaxOpenJTalkPitch, *pitchOpt)
		}
		pitch = *pitchOpt
	}
	var alphaPtr *float64
	if alphaOpt != nil {
		if *alphaOpt < speech.MinOpenJTalkAlpha || *alphaOpt > speech.MaxOpenJTalkAlpha {
			return 0, nil, fmt.Errorf("Open JTalk の `alpha` は `%.2f` 〜 `%.2f` の範囲で指定してください（指定値: `%.3f`）",
				speech.MinOpenJTalkAlpha, speech.MaxOpenJTalkAlpha, *alphaOpt)
		}
		v := *alphaOpt
		alphaPtr = &v
	}
	return pitch, alphaPtr, nil
}

func (b *Bot) handleVoiceSubcommand(
	ctx context.Context,
	e *events.ApplicationCommandInteractionCreate,
	data discord.SlashCommandInteractionData,
	sub string,
	guildID string,
	userID string,
) {
	switch sub {
	case "set":
		provider := data.String("provider")
		if provider != speech.ProviderOpenJTalk && provider != speech.ProviderVoicevox {
			b.editDeferred(e, "⚠️ 無効なプロバイダです（`openjtalk` または `voicevox`）。")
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
				b.editDeferred(e, fmt.Sprintf("⚠️ 速度は `%.2f` 〜 `%.2f` の範囲で指定してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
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
			b.editDeferred(e, fmt.Sprintf("設定の保存に失敗しました: %v", err))
			return
		}

		alphaText := "既定"
		if alphaPtr != nil {
			alphaText = fmt.Sprintf("%.3f", *alphaPtr)
		}
		b.editDeferred(e, fmt.Sprintf(
			"✅ ボイス設定を保存しました（%s）\nエンジン: `%s` / 声種: **%s** / 速度: `%.2fx` / ピッチ: `%.2f` / 声道長: `%s`",
			scopeLabel, provider, voiceLabel, speed, pitch, alphaText,
		))

	case "reset":
		scope := "all"
		if sc, ok := data.OptString("scope"); ok && (sc == "guild" || sc == "global" || sc == "all") {
			scope = sc
		}
		switch scope {
		case "guild":
			deleted, err := b.store.DeleteTTSUserPref(ctx, guildID, userID)
			if err != nil {
				b.editDeferred(e, fmt.Sprintf("削除に失敗しました: %v", err))
				return
			}
			if !deleted {
				b.editDeferred(e, "このサーバー限定の個別設定はありません。")
				return
			}
			b.editDeferred(e, "🔄 このサーバー限定のボイス設定を削除しました。")
		case "global":
			deleted, err := b.store.DeleteTTSUserPref(ctx, "", userID)
			if err != nil {
				b.editDeferred(e, fmt.Sprintf("削除に失敗しました: %v", err))
				return
			}
			if !deleted {
				b.editDeferred(e, "全サーバー共通の個別設定はありません。")
				return
			}
			b.editDeferred(e, "🔄 全サーバー共通のボイス設定を削除しました。")
		default:
			n, err := b.store.DeleteAllTTSUserPrefs(ctx, guildID, userID)
			if err != nil {
				b.editDeferred(e, fmt.Sprintf("削除に失敗しました: %v", err))
				return
			}
			if n == 0 {
				b.editDeferred(e, "個別設定は登録されていません（既にサーバー既定を使用しています）。")
				return
			}
			b.editDeferred(e, "🔄 個別ボイス設定をすべてリセットしました（サーバー既定へ戻ります）。")
		}

	case "show":
		req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
			return
		}
		label := b.formatVoiceLabel(req.Provider, req.VoiceID, req.StyleID)
		alphaText := "既定"
		if req.AlphaScale != nil {
			alphaText = fmt.Sprintf("%.3f", *req.AlphaScale)
		}
		sourceLabel := map[string]string{
			"guild_override":     "このサーバー限定設定",
			"global_pref":        "全サーバー共通設定",
			"guild_default_auto": "サーバー既定（自動分散）",
			"guild_default":      "サーバー既定",
		}[source]
		b.editDeferred(e, fmt.Sprintf(
			"🎙️ **現在の有効ボイス設定**（%s）\nエンジン: `%s`\n声種: **%s**\n速度: `%.2fx` / ピッチ: `%.2f` / 声道長: `%s`\nサーバー音量: `%d%%`",
			sourceLabel, req.Provider, label, req.SpeedScale, req.PitchScale, alphaText, guildCfg.VolumePercent,
		))
	}
}

func (b *Bot) handleGuildDefaultSubcommand(
	ctx context.Context,
	e *events.ApplicationCommandInteractionCreate,
	data discord.SlashCommandInteractionData,
	guildID string,
) {
	if !hasManageGuild(e.Member()) {
		b.editDeferred(e, "⛔ サーバー既定設定の変更には `サーバー管理 (ManageGuild)` 権限が必要です。")
		return
	}

	cfg, err := b.store.GetTTSGuildSettings(ctx, guildID)
	if err != nil {
		b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
		return
	}

	if prov, ok := data.OptString("provider"); ok {
		if prov != speech.ProviderOpenJTalk && prov != speech.ProviderVoicevox {
			b.editDeferred(e, "⚠️ 無効なプロバイダです。")
			return
		}
		cfg.DefaultProvider = prov
	}
	if voiceInput, ok := data.OptString("voice"); ok && strings.TrimSpace(voiceInput) != "" {
		voiceID, styleID, _, err := b.parseVoiceSelection(cfg.DefaultProvider, voiceInput)
		if err != nil {
			b.editDeferred(e, "⚠️ "+err.Error())
			return
		}
		if cfg.DefaultProvider == speech.ProviderVoicevox {
			cfg.StyleID = styleID
		} else {
			cfg.DefaultVoiceID = voiceID
		}
	}
	if speed, ok := data.OptFloat("speed"); ok {
		cfg.SpeedScale = speech.ClampSpeedScale(speed)
	}
	if vol, ok := data.OptInt("volume"); ok {
		if vol < speech.MinVolumePercent || vol > speech.MaxVolumePercent {
			b.editDeferred(e, fmt.Sprintf("⚠️ 音量は `%d` 〜 `%d` (%%) の範囲で指定してください。", speech.MinVolumePercent, speech.MaxVolumePercent))
			return
		}
		cfg.VolumePercent = vol
	}
	if autoAssign, ok := data.OptBool("auto_assign"); ok {
		cfg.AutoAssignOpenJTalk = autoAssign
	}
	autoReadUpdated := false
	if autoReadTiV, ok := data.OptBool("auto_read_text_in_voice"); ok {
		cfg.AutoReadTextInVoice = autoReadTiV
		autoReadUpdated = true
	}

	if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
		b.editDeferred(e, fmt.Sprintf("設定の保存に失敗しました: %v", err))
		return
	}
	if autoReadUpdated && e.GuildID() != nil {
		b.pipeline.SetAutoReadVCChat(*e.GuildID(), cfg.AutoReadTextInVoice)
	}

	voiceLabel := b.formatVoiceLabel(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	b.editDeferred(e, fmt.Sprintf(
		"✅ **サーバー既定 TTS 設定を更新しました**\nエンジン: `%s` / 声種: **%s**\n速度: `%.2fx` / 音量: `%d%%`\nOpen JTalk 自動分散: `%t` / VC 内蔵チャット併読: `%t`",
		cfg.DefaultProvider, voiceLabel, cfg.SpeedScale, cfg.VolumePercent, cfg.AutoAssignOpenJTalk, cfg.AutoReadTextInVoice,
	))
}

func (b *Bot) handleDictSubcommand(
	ctx context.Context,
	e *events.ApplicationCommandInteractionCreate,
	data discord.SlashCommandInteractionData,
	sub string,
	guildID string,
	userID string,
) {
	switch sub {
	case "add":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 辞書の編集には `サーバー管理 (ManageGuild)` 権限が必要です。")
			return
		}
		pattern := data.String("pattern")
		replacement := data.String("replacement")
		isRegex, _ := data.OptBool("is_regex")
		priority := 100
		if p, ok := data.OptInt("priority"); ok {
			priority = p
		}

		draft := store.TTSDictEntry{
			GuildID:     guildID,
			Pattern:     pattern,
			IsRegex:     isRegex,
			Replacement: replacement,
			Priority:    priority,
			CreatedBy:   userID,
		}
		if _, err := speech.ValidateAndCompileDictEntry(draft); err != nil {
			b.editDeferred(e, "⚠️ "+err.Error())
			return
		}

		existing, err := b.store.ListTTSDictEntries(ctx, guildID)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("辞書の確認に失敗しました: %v", err))
			return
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
			b.editDeferred(e, fmt.Sprintf("⚠️ 1サーバーあたりの辞書上限（%d 件）に達しています。", speech.MaxDictEntriesPerGuild))
			return
		}
		draft.Pattern = trimmedPattern

		saved, err := b.store.UpsertTTSDictEntry(ctx, draft)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("辞書の保存に失敗しました: %v", err))
			return
		}
		b.dictCache.Invalidate(guildID)

		kind := "単語"
		if saved.IsRegex {
			kind = "RE2正規表現"
		}
		b.editDeferred(e, fmt.Sprintf(
			"✅ 辞書に登録しました（ID: `%d` / %s / 優先度 `%d`）\n`%s` → `%s`",
			saved.EntryID, kind, saved.Priority, saved.Pattern, saved.Replacement,
		))

	case "remove":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 辞書の編集には `サーバー管理 (ManageGuild)` 権限が必要です。")
			return
		}
		id := int64(data.Int("id"))
		deleted, err := b.store.DeleteTTSDictEntry(ctx, guildID, id)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("削除に失敗しました: %v", err))
			return
		}
		if !deleted {
			b.editDeferred(e, fmt.Sprintf("ID `%d` の辞書エントリは見つかりませんでした。", id))
			return
		}
		b.dictCache.Invalidate(guildID)
		b.editDeferred(e, fmt.Sprintf("🗑️ 辞書エントリ ID `%d` を削除しました。", id))

	case "list":
		entries, err := b.store.ListTTSDictEntries(ctx, guildID)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("一覧取得に失敗しました: %v", err))
			return
		}
		if len(entries) == 0 {
			b.editDeferred(e, "このサーバーの読み替え辞書はまだ登録されていません。")
			return
		}
		var out strings.Builder
		fmt.Fprintf(&out, "**📖 読み替え辞書（%d / %d 件）**\n", len(entries), speech.MaxDictEntriesPerGuild)
		truncated := 0
		for _, ent := range entries {
			kind := "語"
			if ent.IsRegex {
				kind = "re"
			}
			line := fmt.Sprintf("- `#%d` [%s/p%d] `%s` → `%s`\n", ent.EntryID, kind, ent.Priority, ent.Pattern, ent.Replacement)
			if out.Len()+len(line) > 1900 {
				truncated++
				continue
			}
			out.WriteString(line)
		}
		if truncated > 0 {
			fmt.Fprintf(&out, "...ほか %d 件", truncated)
		}
		b.editDeferred(e, out.String())
	}
}

func (b *Bot) resolveAutocompleteProvider(ctx context.Context, guildID, userID, subCmd, optProvider string) string {
	if p := strings.TrimSpace(optProvider); p != "" {
		return p
	}
	if guildID != "" && b.store != nil {
		if subCmd == "guild-default" {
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
	if data.CommandName != "tts" {
		return
	}
	focused := data.Focused()
	if focused.Name != "voice" {
		return
	}
	query := strings.TrimSpace(focused.String())

	optProvider, _ := data.OptString("provider")
	subCmd := ""
	if data.SubCommandName != nil {
		subCmd = *data.SubCommandName
	}
	guildID := ""
	if e.GuildID() != nil {
		guildID = e.GuildID().String()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	provider := b.resolveAutocompleteProvider(ctx, guildID, e.User().ID.String(), subCmd, optProvider)
	cancel()

	var choices []discord.AutocompleteChoice
	if provider == speech.ProviderVoicevox {
		for _, st := range b.catalog.Search(query, 25) {
			name := clampChoiceName(fmt.Sprintf("%s (ID: %d)", st.DisplayName(), st.ID))
			choices = append(choices, discord.AutocompleteChoiceString{
				Name:  name,
				Value: strconv.Itoa(st.ID),
			})
		}
	} else {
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
	if provider == speech.ProviderVoicevox {
		if id, convErr := strconv.Atoi(raw); convErr == nil && id >= 0 {
			if st, ok := b.catalog.Lookup(id); ok {
				return "", st.ID, fmt.Sprintf("%s (ID: %d)", st.DisplayName(), st.ID), nil
			}
			if b.catalog.IsSynced() {
				return "", 0, "", fmt.Errorf("存在しない VOICEVOX スタイル ID です: %d（オートコンプリート候補から選択してください）", id)
			}
			return "", id, fmt.Sprintf("スタイル %d", id), nil
		}
		matches := b.catalog.Search(raw, 1)
		if len(matches) == 1 && strings.EqualFold(matches[0].DisplayName(), raw) {
			return "", matches[0].ID, fmt.Sprintf("%s (ID: %d)", matches[0].DisplayName(), matches[0].ID), nil
		}
		return "", 0, "", fmt.Errorf("VOICEVOX のスタイルID（数値）またはオートコンプリート候補を選択してください: %q", raw)
	}

	v, ok := speech.LookupOpenJTalkVoice(raw)
	if !ok {
		return "", 0, "", fmt.Errorf("無効な Open JTalk 声種です: %q（オートコンプリート候補から選択してください）", raw)
	}
	return v.ID, speech.DefaultStyleID, v.Name, nil
}

func (b *Bot) formatVoiceLabel(provider, voiceID string, styleID int) string {
	if provider == speech.ProviderVoicevox {
		if st, ok := b.catalog.Lookup(styleID); ok {
			return fmt.Sprintf("%s (ID: %d)", st.DisplayName(), st.ID)
		}
		return fmt.Sprintf("スタイル %d", styleID)
	}
	if v, ok := speech.LookupOpenJTalkVoice(voiceID); ok {
		return v.Name
	}
	return voiceID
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

func (b *Bot) editDeferred(e *events.ApplicationCommandInteractionCreate, content string) {
	if _, err := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdate().WithContent(content),
	); err != nil {
		b.logger.Debug("failed to edit deferred response", slog.Any("err", err))
	}
}

// Keep rest referenced cleanly when needed.
var _ = rest.WithCtx
