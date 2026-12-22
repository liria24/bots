package vrcitemsbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/discordx"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/platform/textutil"
	"github.com/liria24/bots/internal/vrcitems"
)

const (
	vrcItemsProfilePrefix = "vrcitems"
	vrcItemsAccentColor   = 0xFC4D50
)

func buildSlashCommands() []discord.ApplicationCommandCreate {
	return buildSlashCommandsForSources(nil)
}

func buildSlashCommandsForSources(sources []vrcitems.ItemSource) []discord.ApplicationCommandCreate {
	var sourceChoices []discord.ApplicationCommandOptionChoiceString
	for _, src := range sources {
		if src == nil || src.ID() == "" {
			continue
		}
		sourceChoices = append(sourceChoices, discord.ApplicationCommandOptionChoiceString{
			Name:  src.DisplayName(),
			Value: src.ID(),
		})
	}

	cmds := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "setup",
			Description: "このサーバーの通知チャンネル設定カードを表示します",
		},
		discord.SlashCommandCreate{
			Name:        "status",
			Description: "現在の通知設定と巡回状態を表示します",
		},
		discord.SlashCommandCreate{
			Name:        "check",
			Description: "新着アイテムを手動チェックします（サーバー管理権限が必要・3分キャッシュ）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "source",
					Description: "対象ソース（省略時は登録済み全ソース）",
					Required:    false,
					Choices:     sourceChoices,
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "unregister",
			Description: "このサーバーへの通知配信を解除します",
		},
		discord.SlashCommandCreate{
			Name:        "mode",
			Description: "画像の表示方法（安全保護設定）を変更します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "policy",
					Description: "表示方法",
					Required:    true,
					Choices: []discord.ApplicationCommandOptionChoiceString{
						{Name: "安全保護（おすすめ: R-18 等の画像は通常のチャンネルで自動非表示）", Value: vrcitems.ImageModeSafe},
						{Name: "画像を常に表示（年齢制限チャンネル向け）", Value: vrcitems.ImageModeAlways},
						{Name: "画像を表示しない（タイトルとリンクのみ）", Value: vrcitems.ImageModeTextOnly},
					},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "blocklist",
			Description: "ショップ／商品ID単位の配信除外リスト管理（オーナー専用）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "add",
					Description: "配信除外対象を追加します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "kind",
							Description: "対象種別",
							Required:    true,
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "shop (ショップID)", Value: "shop"},
								{Name: "item (商品ID)", Value: "item"},
							},
						},
						discord.ApplicationCommandOptionString{
							Name:        "target_id",
							Description: "ショップID または 商品ID",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "source",
							Description: "対象ソース（省略時は既定ソース）",
							Required:    false,
							Choices:     sourceChoices,
						},
						discord.ApplicationCommandOptionString{
							Name:        "reason",
							Description: "理由（任意）",
							Required:    false,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "remove",
					Description: "配信除外対象を解除します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "kind",
							Description: "対象種別",
							Required:    true,
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "shop", Value: "shop"},
								{Name: "item", Value: "item"},
							},
						},
						discord.ApplicationCommandOptionString{
							Name:        "target_id",
							Description: "ショップID または 商品ID",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "source",
							Description: "対象ソース（省略時は既定ソース）",
							Required:    false,
							Choices:     sourceChoices,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "配信除外リストを表示します",
				},
			},
		},
		guildprofile.BuildCommand(),
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "vrc-items Bot の使い方とコマンド一覧を表示します",
		},
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
}

func (b *Bot) handleCommand(e *events.ApplicationCommandInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("このコマンドはサーバー内でのみ実行できます。").WithEphemeral(true))
		return
	}
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}
	switch data.CommandName() {
	case "setup", "status", "check", "unregister", "mode":
		b.handleVRCItemsCommand(e, data, data.CommandName())
	case "profile":
		b.profileHandler("⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。").HandleSlashCommand(e, hasManageGuild(e.Member()))
	case "blocklist":
		if !b.authz.IsOwner(e.User().ID) {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ ブロックリスト管理はオーナー専用です。").WithEphemeral(true))
			return
		}
		sub := ""
		if data.SubCommandName != nil {
			sub = *data.SubCommandName
		}
		b.handleBlocklistCommand(e, sub, data)
	case "help":
		b.handleHelp(e)
	}
}

func (b *Bot) handleVRCItemsCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData, action string) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	guildID := e.GuildID().String()

	switch action {
	case "setup":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 通知設定を変更するには「サーバー管理」権限が必要です。")
			return
		}
		card := vrcitems.BuildSetupCardMessageWithOptions(discordx.SelfAvatarURL(e.Client()), "")
		_, _ = e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(card.Components...),
		)

	case "status":
		subCfg, err := b.store.GetSubscription(ctx, guildID)
		if err != nil {
			b.logger.Error("failed to get subscription for /status", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, "❌ 設定の取得に失敗しました。時間をおいて再度お試しください。")
			return
		}

		chText := "未設定（`/setup` から設定できます）"
		modeText := vrcitems.FormatImageModeLabel(vrcitems.ImageModeSafe)
		if subCfg != nil {
			chText = fmt.Sprintf("<#%s>", subCfg.ChannelID)
			modeText = vrcitems.FormatImageModeLabel(subCfg.ImageMode)
		}
		var sourceLines []string
		for _, src := range b.sources {
			state, _ := b.store.GetSourceState(ctx, src.ID())
			lastCheck := "未実行"
			totalItems := "不明"
			if state != nil {
				if state.LastCheckAt != nil {
					lastCheck = fmt.Sprintf("<t:%d:R>", state.LastCheckAt.Unix())
				}
				if state.TotalCount != nil {
					totalItems = formatComma(*state.TotalCount) + " 件"
				}
			}
			sourceLines = append(sourceLines, fmt.Sprintf("- **%s**: 最終巡回 %s / 対象 %s", src.DisplayName(), lastCheck, totalItems))
		}
		b.editDeferred(e, fmt.Sprintf(
			"**通知先チャンネル**: %s\n**画像表示モード**: %s\n**監視ソース状態**:\n%s",
			chText, modeText, strings.Join(sourceLines, "\n"),
		))

	case "check":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 手動チェックは「サーバー管理」権限を持つメンバーのみ実行できます。")
			return
		}
		targetSource, _ := data.OptString("source")
		targetSource = strings.TrimSpace(targetSource)
		var targets []vrcitems.ItemSource
		if targetSource != "" {
			src, ok := b.sourceMap[targetSource]
			if !ok {
				b.editDeferred(e, fmt.Sprintf("⚠️ 未登録のソースです: `%s`", targetSource))
				return
			}
			targets = []vrcitems.ItemSource{src}
		} else {
			targets = b.sources
		}

		var lines []string
		for _, src := range targets {
			poller := b.getPoller(src.ID())
			if poller == nil {
				lines = append(lines, fmt.Sprintf("- **%s**: ポーラー未初期化", src.DisplayName()))
				continue
			}
			summary, err := poller.CheckNow(ctx)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					lines = append(lines, fmt.Sprintf("- **%s**: ⏳ チェックと配信をバックグラウンドで継続中です", src.DisplayName()))
					continue
				}
				b.logger.Error("manual check failed", slog.String("source", src.ID()), slog.Any("err", err))
				lines = append(lines, fmt.Sprintf("- **%s**: ❌ チェックに失敗しました（時間をおいて再度お試しください）", src.DisplayName()))
				continue
			}
			cacheNote := ""
			if summary.Cached {
				cacheNote = "（3分キャッシュ）"
			}
			dryNote := ""
			if summary.DryRun {
				dryNote = " [試験運用]"
			}
			lines = append(lines, fmt.Sprintf("- **%s**%s%s: 取得 %d 件 / 新着 %d 件", src.DisplayName(), cacheNote, dryNote, summary.FetchedCount, summary.NewCount))
		}
		b.editDeferred(e, "✅ 手動チェック結果:\n"+strings.Join(lines, "\n"))

	case "unregister":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 解除には「サーバー管理」権限が必要です。")
			return
		}
		deleted, err := b.store.DeleteSubscriptionByGuild(ctx, guildID)
		if err != nil {
			b.logger.Error("failed to delete subscription", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, "❌ 解除に失敗しました。時間をおいて再度お試しください。")
			return
		}
		if !deleted {
			b.editDeferred(e, "このサーバーには通知チャンネルが登録されていません。")
			return
		}
		b.editDeferred(e, "🗑️ このサーバーの通知設定を解除しました。")

	case "mode":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 変更には「サーバー管理」権限が必要です。")
			return
		}
		policy := data.String("policy")
		if !vrcitems.IsValidImageMode(policy) {
			b.editDeferred(e, "⚠️ 無効な画像表示モードです。")
			return
		}
		updated, err := b.store.SetSubscriptionImageMode(ctx, guildID, policy, time.Now().UTC())
		if err != nil {
			b.logger.Error("failed to update image mode", slog.String("guild_id", guildID), slog.Any("err", err))
			b.editDeferred(e, "❌ 更新に失敗しました。時間をおいて再度お試しください。")
			return
		}
		if !updated {
			b.editDeferred(e, "⚠️ 先に `/setup` で通知チャンネルを登録してください。")
			return
		}
		b.editDeferred(e, fmt.Sprintf("✅ 画像表示モードを「%s」に変更しました。", vrcitems.FormatImageModeLabel(policy)))
	}
}

func (b *Bot) handleBlocklistCommand(e *events.ApplicationCommandInteractionCreate, sub string, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch sub {
	case "add":
		kind := data.String("kind")
		target := strings.TrimSpace(data.String("target_id"))
		if target == "" {
			b.editDeferred(e, "⚠️ 対象IDを指定してください。")
			return
		}
		sourceID := b.resolveCommandSource(data)
		if _, ok := b.sourceMap[sourceID]; !ok {
			b.editDeferred(e, fmt.Sprintf("⚠️ 未登録のソースです: `%s`", sourceID))
			return
		}
		reason, _ := data.OptString("reason")
		reason = clampRunes(strings.TrimSpace(reason), 200)
		if err := b.store.AddBlocklistEntry(ctx, store.BlocklistEntry{
			Kind:     kind,
			SourceID: sourceID,
			TargetID: target,
			Reason:   reason,
		}); err != nil {
			b.logger.Error("failed to add blocklist entry", slog.Any("err", err))
			b.editDeferred(e, "❌ 追加に失敗しました。時間をおいて再度お試しください。")
			return
		}
		if b.safety != nil {
			b.safety.Invalidate()
		}
		b.editDeferred(e, fmt.Sprintf("✅ ブロックリストに追加しました: `[%s] %s:%s`", kind, sourceID, target))

	case "remove":
		kind := data.String("kind")
		target := strings.TrimSpace(data.String("target_id"))
		sourceID := b.resolveCommandSource(data)
		if _, ok := b.sourceMap[sourceID]; !ok {
			b.editDeferred(e, fmt.Sprintf("⚠️ 未登録のソースです: `%s`", sourceID))
			return
		}
		removed, err := b.store.RemoveBlocklistEntry(ctx, kind, sourceID, target)
		if err != nil {
			b.logger.Error("failed to remove blocklist entry", slog.Any("err", err))
			b.editDeferred(e, "❌ 削除に失敗しました。時間をおいて再度お試しください。")
			return
		}
		if !removed {
			b.editDeferred(e, "該当エントリが見つかりませんでした。")
			return
		}
		if b.safety != nil {
			b.safety.Invalidate()
		}
		b.editDeferred(e, fmt.Sprintf("🗑️ ブロックリストから削除しました: `[%s] %s:%s`", kind, sourceID, target))

	case "list":
		entries, err := b.store.ListBlocklist(ctx, "")
		if err != nil {
			b.logger.Error("failed to list blocklist", slog.Any("err", err))
			b.editDeferred(e, "❌ 一覧取得に失敗しました。時間をおいて再度お試しください。")
			return
		}
		if len(entries) == 0 {
			b.editDeferred(e, "ブロックリストは空です。")
			return
		}
		var lines []string
		for _, ent := range entries {
			lines = append(lines, fmt.Sprintf("- [%s] `%s:%s` %s", ent.Kind, ent.SourceID, ent.TargetID, clampRunes(strings.TrimSpace(ent.Reason), 100)))
		}
		b.editDeferred(e, joinLinesWithinLimit("**ブロックリスト**:\n", lines, 2000))
	}
}

func (b *Bot) profileHandler(deniedMsg string) *guildprofile.Handler {
	return guildprofile.NewHandler(guildprofile.HandlerConfig{
		Prefix:          vrcItemsProfilePrefix,
		BotDisplayName:  "vrc-items",
		AccentColor:     vrcItemsAccentColor,
		AutoBio:         b.buildAutoBio,
		Logger:          b.logger,
		ManageDeniedMsg: deniedMsg,
	})
}

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if e.GuildID() == nil {
		if e.Channel().Type() == discord.ChannelTypeDM && vrcitems.IsDMSetupCustomID(e.Data.CustomID()) {
			b.handleDMSetupComponent(e)
		}
		return
	}
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		return
	}
	avatarURL := discordx.SelfAvatarURL(e.Client())
	if btn, ok := e.Data.(discord.ButtonInteractionData); ok && btn.CustomID() == vrcitems.CustomIDWelcomeOpenHelp {
		_ = e.CreateMessage(discord.NewMessageCreateV2(buildHelpComponents(avatarURL)...).WithEphemeral(true))
		return
	}
	if !hasManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ 通知設定を変更するには「サーバー管理」権限が必要です。").WithEphemeral(true))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := *e.GuildID()
	if b.profileHandler("⛔ 通知設定を変更するには「サーバー管理」権限が必要です。").HandleComponent(e, guildID, e.Data.CustomID(), true) {
		return
	}

	switch d := e.Data.(type) {
	case discord.ButtonInteractionData:
		if d.CustomID() == vrcitems.CustomIDWelcomeOpenSetup {
			card := vrcitems.BuildSetupCardMessageWithOptions(avatarURL, "")
			_ = e.CreateMessage(discord.NewMessageCreateV2(card.Components...).WithEphemeral(true))
		}

	case discord.MenuActionItemInteractionData:
		if vrcitems.IsCardOpenSetupCustomID(d.CustomID()) {
			card := vrcitems.BuildSetupCardMessageWithOptions(avatarURL, "")
			_ = e.CreateMessage(discord.NewMessageCreateV2(card.Components...).WithEphemeral(true))
		}

	case discord.ChannelSelectMenuInteractionData:
		if d.CustomID() != vrcitems.CustomIDSetupChannel || len(d.Values) == 0 {
			return
		}
		if err := e.DeferUpdateMessage(); err != nil {
			return
		}
		chID := d.Values[0]
		if err := validateGuildNotificationChannel(ctx, e.Client().Rest, guildID, chID); err != nil {
			_, _ = e.Client().Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent(err.Error()).WithEphemeral(true))
			return
		}

		existing, _ := b.store.GetSubscription(ctx, guildID.String())
		mode := vrcitems.ImageModeSafe
		sources := b.sourceIDs()
		if existing != nil {
			if vrcitems.IsValidImageMode(existing.ImageMode) {
				mode = existing.ImageMode
			}
			if len(existing.Sources) > 0 {
				sources = slices.Clone(existing.Sources)
			}
		}
		if _, err := b.store.UpsertSubscription(ctx, store.Subscription{
			GuildID:   guildID.String(),
			ChannelID: chID.String(),
			Sources:   sources,
			ImageMode: mode,
		}); err != nil {
			b.logger.Error("failed to upsert subscription from setup card", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			_, _ = e.Client().Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("❌ 保存に失敗しました。時間をおいて再度お試しください。").WithEphemeral(true))
			return
		}

		inPlaceConfirm := !e.Message.Flags.Has(discord.MessageFlagEphemeral) && e.Channel().ID() == chID
		if inPlaceConfirm {
			if b.onboarding != nil {
				b.onboarding.CancelPendingOnboarding(guildID)
			}
			if _, uErr := e.Client().Rest.UpdateInteractionResponse(
				e.ApplicationID(),
				e.Token(),
				discord.NewMessageUpdateV2(vrcitems.BuildInstallConfirmComponents(chID, mode, avatarURL)...),
			); uErr != nil {
				b.logger.Warn("failed to update setup card into install confirm", slog.String("guild_id", guildID.String()), slog.Any("err", uErr))
			}
			return
		}

		if existing == nil || existing.ChannelID != chID.String() {
			if _, postErr := e.Client().Rest.CreateMessage(chID, vrcitems.BuildInstallConfirmMessage(chID, mode, avatarURL), rest.WithCtx(ctx)); postErr != nil {
				if vrcitems.IsForbiddenDiscordErr(postErr) || vrcitems.IsMissingDiscordTargetErr(postErr) {
					restoreSubscription(ctx, b.store, guildID.String(), existing)
					_, _ = e.Client().Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("⚠️ 選択したチャンネルにメッセージを送信できませんでした。Bot に「チャンネルを見る」「メッセージを送信」「埋め込みリンク」権限を付与するか、別のチャンネルを選んでください。").WithEphemeral(true))
					return
				}
				b.logger.Warn("failed to post install confirmation card", slog.String("guild_id", guildID.String()), slog.String("channel_id", chID.String()), slog.Any("err", postErr))
			}
		}
		if b.onboarding != nil {
			b.onboarding.CancelPendingOnboarding(guildID)
		}

		if _, uErr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(
				discord.NewContainer(
					discord.NewTextDisplay("### ✅ 通知先チャンネルを設定しました"),
					discord.NewTextDisplay(fmt.Sprintf("通知先: <#%s>\n画像表示モード: **%s**", chID.String(), vrcitems.FormatImageModeLabel(mode))),
				).WithAccentColor(0x22C55E),
			),
		); uErr != nil {
			b.logger.Warn("failed to update setup card after channel selection", slog.String("guild_id", guildID.String()), slog.Any("err", uErr))
		}

	case discord.StringSelectMenuInteractionData:
		if d.CustomID() != vrcitems.CustomIDSetupImageMode || len(d.Values) == 0 {
			return
		}
		policy := d.Values[0]
		if !vrcitems.IsValidImageMode(policy) {
			return
		}
		updated, err := b.store.SetSubscriptionImageMode(ctx, guildID.String(), policy, time.Now().UTC())
		if err != nil {
			b.logger.Error("failed to update image mode from setup card", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("❌ 更新に失敗しました。時間をおいて再度お試しください。").WithEphemeral(true))
			return
		}
		if !updated {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("先に上のメニューから通知先チャンネルを選択してください。").WithEphemeral(true))
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(fmt.Sprintf("✅ 画像表示モードを「%s」に設定しました。", vrcitems.FormatImageModeLabel(policy))).WithEphemeral(true))
	}
}

type dmSetupRestClient interface {
	vrcitems.GuildManagerVerifier
	guildChannelGetter
	GetGuildChannels(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.GuildChannel, error)
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
}

func (b *Bot) handleDMSetupComponent(e *events.ComponentInteractionCreate) {
	if err := e.DeferUpdateMessage(); err != nil {
		return
	}
	action, ok := vrcitems.ParseDMSetupCustomID(e.Data.CustomID())
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rc := e.Client().Rest
	guild, err := vrcitems.VerifyGuildManager(ctx, rc, action.GuildID, e.User().ID)
	if err != nil {
		if errors.Is(err, vrcitems.ErrGuildManagePermissionRequired) {
			_, _ = rc.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("⛔ このサーバーの通知設定を変更するには「サーバー管理」権限が必要です。").WithEphemeral(true))
			return
		}
		if vrcitems.IsMissingDiscordTargetErr(err) {
			_, _ = rc.UpdateInteractionResponse(
				e.ApplicationID(),
				e.Token(),
				discord.NewMessageUpdateV2(
					discord.NewContainer(
						discord.NewTextDisplay("### 初期設定を続けられませんでした"),
						discord.NewTextDisplay("対象のサーバーが見つかりませんでした。Bot がサーバーから削除された可能性があります。"),
					).WithAccentColor(0xF59E0B),
				),
			)
			return
		}
		b.logger.Warn("failed to verify guild manager for dm setup", slog.String("guild_id", action.GuildID.String()), slog.String("user_id", e.User().ID.String()), slog.Any("err", err))
		_, _ = rc.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("⚠️ サーバー情報の確認に失敗しました。時間をおいて再度お試しください。").WithEphemeral(true))
		return
	}

	guildName := ""
	if guild != nil {
		guildName = guild.Name
	}
	avatarURL := discordx.SelfAvatarURL(e.Client())

	switch action.Kind {
	case vrcitems.DMSetupActionChannel:
		d, ok := e.Data.(discord.StringSelectMenuInteractionData)
		if !ok || len(d.Values) == 0 {
			return
		}
		chID, parseErr := snowflake.Parse(d.Values[0])
		if parseErr != nil || chID == 0 {
			return
		}
		channels, chErr := rc.GetGuildChannels(action.GuildID, rest.WithCtx(ctx))
		if chErr != nil {
			b.logger.Warn("failed to list guild channels for dm setup", slog.String("guild_id", action.GuildID.String()), slog.Any("err", chErr))
			_, _ = rc.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("⚠️ チャンネル一覧の取得に失敗しました。時間をおいて再度お試しください。").WithEphemeral(true))
			return
		}
		comps := vrcitems.BuildDMSetupCardComponents(vrcitems.DMSetupCardState{
			GuildID:           action.GuildID,
			GuildName:         guildName,
			Channels:          vrcitems.CollectNotificationChannelOptions(channels),
			SelectedChannelID: chID,
			ImageMode:         action.ImageMode,
			Page:              action.Page,
			AvatarURL:         avatarURL,
		})
		_, _ = rc.UpdateInteractionResponse(e.ApplicationID(), e.Token(), discord.NewMessageUpdateV2(comps...))

	case vrcitems.DMSetupActionMode:
		d, ok := e.Data.(discord.StringSelectMenuInteractionData)
		if !ok || len(d.Values) == 0 {
			return
		}
		mode := d.Values[0]
		if !vrcitems.IsValidImageMode(mode) {
			return
		}
		channels, chErr := rc.GetGuildChannels(action.GuildID, rest.WithCtx(ctx))
		if chErr != nil {
			b.logger.Warn("failed to list guild channels for dm setup mode", slog.String("guild_id", action.GuildID.String()), slog.Any("err", chErr))
			_, _ = rc.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("⚠️ チャンネル一覧の取得に失敗しました。時間をおいて再度お試しください。").WithEphemeral(true))
			return
		}
		comps := vrcitems.BuildDMSetupCardComponents(vrcitems.DMSetupCardState{
			GuildID:           action.GuildID,
			GuildName:         guildName,
			Channels:          vrcitems.CollectNotificationChannelOptions(channels),
			SelectedChannelID: action.ChannelID,
			ImageMode:         mode,
			Page:              action.Page,
			AvatarURL:         avatarURL,
		})
		_, _ = rc.UpdateInteractionResponse(e.ApplicationID(), e.Token(), discord.NewMessageUpdateV2(comps...))

	case vrcitems.DMSetupActionPrev, vrcitems.DMSetupActionNext:
		channels, chErr := rc.GetGuildChannels(action.GuildID, rest.WithCtx(ctx))
		if chErr != nil {
			b.logger.Warn("failed to list guild channels for dm setup pagination", slog.String("guild_id", action.GuildID.String()), slog.Any("err", chErr))
			_, _ = rc.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent("⚠️ チャンネル一覧の取得に失敗しました。時間をおいて再度お試しください。").WithEphemeral(true))
			return
		}
		comps := vrcitems.BuildDMSetupCardComponents(vrcitems.DMSetupCardState{
			GuildID:           action.GuildID,
			GuildName:         guildName,
			Channels:          vrcitems.CollectNotificationChannelOptions(channels),
			SelectedChannelID: action.ChannelID,
			ImageMode:         action.ImageMode,
			Page:              action.Page,
			AvatarURL:         avatarURL,
		})
		_, _ = rc.UpdateInteractionResponse(e.ApplicationID(), e.Token(), discord.NewMessageUpdateV2(comps...))

	case vrcitems.DMSetupActionConfirm:
		comps, _ := b.confirmDMSetup(ctx, rc, action.GuildID, guildName, action.ChannelID, action.ImageMode, avatarURL)
		_, _ = rc.UpdateInteractionResponse(e.ApplicationID(), e.Token(), discord.NewMessageUpdateV2(comps...))
	}
}

func (b *Bot) confirmDMSetup(
	ctx context.Context,
	rc dmSetupRestClient,
	guildID snowflake.ID,
	guildName string,
	channelID snowflake.ID,
	imageMode string,
	avatarURL string,
) ([]discord.LayoutComponent, bool) {
	if !vrcitems.IsValidImageMode(imageMode) {
		imageMode = vrcitems.ImageModeSafe
	}
	renderRetryCard := func(notice string) []discord.LayoutComponent {
		var opts []vrcitems.DMChannelOption
		page := 0
		if channels, err := rc.GetGuildChannels(guildID, rest.WithCtx(ctx)); err == nil {
			opts = vrcitems.CollectNotificationChannelOptions(channels)
			for idx, opt := range opts {
				if opt.ID == channelID {
					page = idx / 25
					break
				}
			}
		}
		return vrcitems.BuildDMSetupCardComponents(vrcitems.DMSetupCardState{
			GuildID:           guildID,
			GuildName:         guildName,
			Channels:          opts,
			SelectedChannelID: channelID,
			ImageMode:         imageMode,
			Page:              page,
			AvatarURL:         avatarURL,
			Notice:            notice,
		})
	}

	if err := validateGuildNotificationChannel(ctx, rc, guildID, channelID); err != nil {
		return renderRetryCard(err.Error()), false
	}

	var existing *store.Subscription
	sources := b.sourceIDs()
	if b.store != nil {
		existing, _ = b.store.GetSubscription(ctx, guildID.String())
		if existing != nil && len(existing.Sources) > 0 {
			sources = slices.Clone(existing.Sources)
		}
		if _, err := b.store.UpsertSubscription(ctx, store.Subscription{
			GuildID:   guildID.String(),
			ChannelID: channelID.String(),
			Sources:   sources,
			ImageMode: imageMode,
		}); err != nil {
			b.logger.Error("failed to upsert subscription from dm setup", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return renderRetryCard("❌ 保存に失敗しました。時間をおいて再度お試しください。"), false
		}
	}

	notice := ""
	if _, postErr := rc.CreateMessage(channelID, vrcitems.BuildInstallConfirmMessage(channelID, imageMode, avatarURL), rest.WithCtx(ctx)); postErr != nil {
		if vrcitems.IsForbiddenDiscordErr(postErr) || vrcitems.IsMissingDiscordTargetErr(postErr) {
			restoreSubscription(ctx, b.store, guildID.String(), existing)
			return renderRetryCard("⚠️ 選択したチャンネルにメッセージを送信できませんでした。Bot に「チャンネルを見る」「メッセージを送信」「埋め込みリンク」権限を付与するか、別のチャンネルを選んでください。"), false
		}
		b.logger.Warn("failed to post install confirmation card from dm setup", slog.String("guild_id", guildID.String()), slog.String("channel_id", channelID.String()), slog.Any("err", postErr))
		notice = "※ チャンネルへの完了メッセージ送信に失敗しました。Bot の送信権限をご確認ください。"
	}

	if b.onboarding != nil {
		b.onboarding.CancelPendingOnboarding(guildID)
	}
	return vrcitems.BuildDMSetupCompleteComponents(guildName, guildID, channelID, imageMode, avatarURL, notice), true
}

func restoreSubscription(ctx context.Context, st store.VRCItemsStore, guildID string, prev *store.Subscription) {
	if st == nil {
		return
	}
	if prev == nil {
		_, _ = st.DeleteSubscriptionByGuild(ctx, guildID)
		return
	}
	_, _ = st.UpsertSubscription(ctx, *prev)
}

func (b *Bot) handleModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		return
	}
	b.profileHandler("⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。").HandleModalSubmit(e, *e.GuildID(), hasManageGuild(e.Member()))
}

func (b *Bot) buildAutoBio() string {
	var names []string
	for _, s := range b.sources {
		names = append(names, s.DisplayName())
	}
	if len(names) == 0 {
		names = []string{"BOOTH"}
	}
	return guildprofile.ClampBio(fmt.Sprintf(
		"VRChat 新着アイテム通知 Bot（対応: %s）\n/setup で通知先設定・/status で状態確認・/mode で画像表示切替",
		strings.Join(names, "・"),
	))
}

func buildHelpComponents(avatarURL string) []discord.LayoutComponent {
	items := make([]discord.ContainerSubComponent, 0, 5)
	title := discord.NewTextDisplay("## 🛍️ vrc-items ヘルプ")
	desc := discord.NewTextDisplay("VRChat の新着アイテムをリッチカード形式でリアルタイム通知する Bot です。")
	if avatarURL != "" {
		items = append(items, discord.NewSection(title, desc).WithAccessory(
			discord.NewThumbnail(avatarURL).WithSize(discord.ThumbnailSizeSmall),
		))
	} else {
		items = append(items, title, desc)
	}
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"基本コマンド",
				discord.NewTextDisplay(
					"`/setup` 通知チャンネル設定カードを表示（サーバー管理権限が必要）\n"+
						"`/status` 通知チャンネル・最終巡回時刻・総件数を確認\n"+
						"`/mode` 画像の表示方法（安全保護設定）を変更\n"+
						"`/check` 手動チェックを実行（3分キャッシュ・サーバー管理権限が必要）\n"+
						"`/unregister` このサーバーへの通知配信を解除",
				),
			).WithExpanded(true),
			discord.NewCollapsibleItem(
				"サーバー設定",
				discord.NewTextDisplay(
					"`/profile` このサーバー専用の名前・アイコン・バナー・自己紹介を設定\n"+
						"※ 専用招待リンクから追加すると、DM に初期設定メニューが届きます。後から `/setup` でいつでも変更できます。",
				),
			),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(vrcItemsAccentColor),
	}
}

func (b *Bot) handleHelp(e *events.ApplicationCommandInteractionCreate) {
	_ = e.CreateMessage(discord.NewMessageCreateV2(buildHelpComponents(discordx.SelfAvatarURL(e.Client()))...).WithEphemeral(true))
}

func (b *Bot) resolveCommandSource(data discord.SlashCommandInteractionData) string {
	if s, ok := data.OptString("source"); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return b.defaultSourceID()
}

type guildChannelGetter interface {
	GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error)
}

func validateGuildNotificationChannel(ctx context.Context, rc guildChannelGetter, guildID, chID snowflake.ID) error {
	if guildID == 0 || chID == 0 {
		return errors.New("⚠️ 無効なチャンネル指定です。")
	}
	if rc == nil {
		return errors.New("⚠️ 一時的なエラーが発生しました。時間をおいて再度お試しください。")
	}
	ch, err := rc.GetChannel(chID, rest.WithCtx(ctx))
	if err != nil {
		return errors.New("⚠️ チャンネル情報の取得に失敗しました。")
	}
	guildCh, ok := ch.(discord.GuildChannel)
	if !ok || guildCh.GuildID() != guildID {
		return errors.New("⚠️ このサーバーに属するチャンネルのみ選択できます。")
	}
	if !vrcitems.IsAllowedNotificationChannelType(ch.Type()) {
		return errors.New("⚠️ テキストチャンネルまたはアナウンスチャンネルのみ選択できます。")
	}
	return nil
}

func hasManageGuild(member *discord.ResolvedMember) bool {
	return discordx.HasManageGuild(member)
}

func (b *Bot) editDeferred(e *events.ApplicationCommandInteractionCreate, content string) {
	discordx.EditDeferred(e, b.logger, slog.LevelWarn, content)
}

func clampRunes(s string, maxRunes int) string {
	return textutil.ClampRunes(s, maxRunes)
}

func joinLinesWithinLimit(header string, lines []string, maxRunes int) string {
	return textutil.JoinLinesWithinLimit(header, lines, maxRunes)
}

func formatComma(n int64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
