package tts

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

func buildSlashCommands() []discord.ApplicationCommandCreate {
	styleChoices := make([]discord.ApplicationCommandOptionChoiceInt, 0, 4)
	for _, st := range speech.AllowedStyles() {
		styleChoices = append(styleChoices, discord.ApplicationCommandOptionChoiceInt{
			Name:  st.Name,
			Value: st.ID,
		})
	}

	minSpeed := 0.5
	maxSpeed := 2.0
	minVolume := speech.MinVolumePercent
	maxVolume := speech.MaxVolumePercent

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
			Name:        "voice",
			Description: "話者スタイルを変更します（0.vvm ずんだもん基本4種）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{
					Name:        "style",
					Description: "話者スタイル",
					Required:    true,
					Choices:     styleChoices,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "speed",
			Description: "読み上げ速度を変更します (0.5〜2.0)",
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
			Description: "読み上げ音量を変更します (10%〜200%、標準100%)",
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
			Name:        "dict",
			Description: "サーバー専用の読み上げ辞書（単語／正規表現）を管理します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "add",
					Description: "読み替えルールを登録します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "pattern",
							Description: "対象の単語または正規表現パターン",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "reading",
							Description: "読み上げテキスト",
							Required:    true,
						},
						discord.ApplicationCommandOptionBool{
							Name:        "regex",
							Description: "正規表現として扱うか（既定: false）",
							Required:    false,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "remove",
					Description: "読み替えルールを削除します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "pattern",
							Description: "削除する単語または正規表現パターン",
							Required:    true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "登録されている辞書一覧を表示します",
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "vcchat",
			Description: "接続中 VC 内蔵チャットの自動読み上げを切り替えます",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{
					Name:        "enabled",
					Description: "VC 内蔵チャットの自動読み上げを有効にするか",
					Required:    true,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "TTS Bot のコマンド一覧を表示します",
		},
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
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
	case "join", "leave", "skip", "voice", "speed", "volume", "dict", "vcchat":
		b.handleTTSCommand(e, data, data.CommandName())
	case "help":
		embed := discord.NewEmbed().
			WithTitle("🗣️ TTS Voice Reader Help").
			WithDescription("VOICEVOX（0.vvm ずんだもん基本4スタイル）+ DAVE E2EE 読み上げ Bot").
			WithColor(0x22C55E).
			AddField("`/join`", "参加中の VC へ接続し、指定チャンネル（または VC 内蔵チャット）を読み上げます。", false).
			AddField("`/leave` / `/skip`", "切断または読み上げスキップを行います。", false).
			AddField("`/voice` / `/speed` / `/volume`", "話者スタイル（3/1/7/5）、速度（0.5〜2.0）、音量（10〜200%、標準100%）を設定します。", false).
			AddField("`/dict add|remove|list`", "サーバー専用の読み替え辞書（単語・正規表現）を管理します。", false).
			AddField("`/vcchat`", "接続中 VC 内蔵チャットの自動読み上げを切り替えます。", false)
		_ = e.CreateMessage(discord.NewMessageCreate().WithEmbeds(embed).WithEphemeral(true))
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
		if cfg, cfgErr := b.store.GetTTSGuildSettings(ctx, guildID.String()); cfgErr == nil {
			b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
		}
		b.editDeferred(e, fmt.Sprintf("🔊 <#%s> へ接続します（読み上げ対象: <#%s>）。", vcID.String(), textChID.String()))

	case "leave":
		if !b.pipeline.Leave(ctx, guildID) {
			b.editDeferred(e, "現在ボイスチャンネルに接続していません。")
			return
		}
		b.editDeferred(e, "👋 ボイスチャンネルから切断しました。")

	case "skip":
		if !b.pipeline.Skip(guildID) {
			b.editDeferred(e, "現在ボイスチャンネルに接続していません。")
			return
		}
		b.editDeferred(e, "⏭️ 現在の読み上げと待機キューをスキップしました。")

	case "voice":
		styleID := data.Int("style")
		st, ok := speech.ValidateStyleID(styleID)
		if !ok {
			b.editDeferred(e, "⚠️ 0.vvm 内のずんだもん基本4スタイル（ID: 3, 1, 7, 5）のみ選択できます。")
			return
		}
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
			return
		}
		cfg.StyleID = st.ID
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の保存に失敗しました: %v", err))
			return
		}
		b.editDeferred(e, fmt.Sprintf("✅ 話者スタイルを **%s** (`ID: %s`) に設定しました。", st.Name, strconv.Itoa(st.ID)))

	case "speed":
		rate := data.Float("rate")
		if rate < 0.5 || rate > 2.0 {
			b.editDeferred(e, "⚠️ 速度は `0.5` 〜 `2.0` の範囲で指定してください。")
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
		b.editDeferred(e, fmt.Sprintf("✅ 読み上げ速度を `%.2fx` に設定しました。", rate))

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

	case "dict":
		b.handleDictSubcommand(ctx, e, data, guildID)

	case "vcchat":
		enabled := data.Bool("enabled")
		cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
			return
		}
		cfg.AutoReadTextInVoice = enabled
		if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の保存に失敗しました: %v", err))
			return
		}
		b.pipeline.SetAutoReadVCChat(guildID, enabled)
		if enabled {
			b.editDeferred(e, "✅ VC 内蔵チャットの自動読み上げを **有効** にしました。")
		} else {
			b.editDeferred(e, "✅ VC 内蔵チャットの自動読み上げを **無効** にしました。")
		}
	}
}

func (b *Bot) handleDictSubcommand(
	ctx context.Context,
	e *events.ApplicationCommandInteractionCreate,
	data discord.SlashCommandInteractionData,
	guildID snowflake.ID,
) {
	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}

	switch sub {
	case "add":
		pattern := strings.TrimSpace(data.String("pattern"))
		reading := strings.TrimSpace(data.String("reading"))
		isRegex, _ := data.OptBool("regex")
		if reading == "" {
			b.editDeferred(e, "⚠️ 読み方は空にできません。")
			return
		}
		if err := speech.ValidateDictPattern(pattern, isRegex); err != nil {
			b.editDeferred(e, fmt.Sprintf("⚠️ %v", err))
			return
		}
		entries, err := b.store.ListTTSDictionary(ctx, guildID.String())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("辞書の確認に失敗しました: %v", err))
			return
		}
		exists := false
		for _, ent := range entries {
			if ent.Pattern == pattern {
				exists = true
				break
			}
		}
		if !exists && len(entries) >= speech.MaxGuildDictEntries {
			b.editDeferred(e, fmt.Sprintf("⚠️ このサーバーの辞書登録数は上限（%d件）に達しています。", speech.MaxGuildDictEntries))
			return
		}
		if err := b.store.UpsertTTSDictionaryEntry(ctx, store.TTSDictionaryEntry{
			GuildID:   guildID.String(),
			Pattern:   pattern,
			Reading:   reading,
			IsRegex:   isRegex,
			CreatedBy: e.User().ID.String(),
		}); err != nil {
			b.editDeferred(e, fmt.Sprintf("辞書の登録に失敗しました: %v", err))
			return
		}
		b.invalidateGuildDict(guildID.String())
		kindLabel := "単語"
		if isRegex {
			kindLabel = "正規表現"
		}
		b.editDeferred(e, fmt.Sprintf("✅ 辞書に登録しました（%s）: `%s` → `%s`", kindLabel, pattern, reading))

	case "remove":
		pattern := strings.TrimSpace(data.String("pattern"))
		removed, err := b.store.DeleteTTSDictionaryEntry(ctx, guildID.String(), pattern)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("辞書の削除に失敗しました: %v", err))
			return
		}
		if !removed {
			b.editDeferred(e, "該当する辞書エントリが見つかりませんでした。")
			return
		}
		b.invalidateGuildDict(guildID.String())
		b.editDeferred(e, fmt.Sprintf("🗑️ 辞書から削除しました: `%s`", pattern))

	case "list":
		entries, err := b.store.ListTTSDictionary(ctx, guildID.String())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("辞書の取得に失敗しました: %v", err))
			return
		}
		if len(entries) == 0 {
			b.editDeferred(e, "このサーバーには辞書ルールが登録されていません。")
			return
		}
		limit := min(25, len(entries))
		lines := make([]string, 0, limit+1)
		for _, ent := range entries[:limit] {
			tag := "単語"
			if ent.IsRegex {
				tag = "正規表現"
			}
			lines = append(lines, fmt.Sprintf("- [%s] `%s` → `%s`", tag, ent.Pattern, ent.Reading))
		}
		if len(entries) > limit {
			lines = append(lines, fmt.Sprintf("...他 %d 件（全 %d 件）", len(entries)-limit, len(entries)))
		}
		b.editDeferred(e, "**読み上げ辞書一覧**:\n"+strings.Join(lines, "\n"))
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

// Keep rest referenced cleanly when needed.
var _ = rest.WithCtx
