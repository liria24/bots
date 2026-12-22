package vrcitemsbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/platform/store"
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
			Description: "サムネイル画像の表示モード（NSFW安全保護）を変更します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "policy",
					Description: "表示ポリシー",
					Required:    true,
					Choices: []discord.ApplicationCommandOptionChoiceString{
						{Name: "安全保護（既定: 警戒ワードは非NSFW chで非表示）", Value: vrcitems.ImageModeSafe},
						{Name: "画像常時表示（NSFWチャンネル推奨）", Value: vrcitems.ImageModeAlways},
						{Name: "タイトル・リンクのみ（画像非表示）", Value: vrcitems.ImageModeTextOnly},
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
		if !hasManageGuild(e.Member()) {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。").WithEphemeral(true))
			return
		}
		avatarURL := ""
		if self, ok := e.Client().Caches.SelfUser(); ok {
			avatarURL = self.EffectiveAvatarURL()
		}
		_ = e.CreateMessage(discord.NewMessageCreateV2(
			guildprofile.BuildCard(vrcItemsProfilePrefix, "vrc-items", avatarURL, b.buildAutoBio(), vrcItemsAccentColor, "")...,
		).WithEphemeral(true))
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
		card := vrcitems.BuildSetupCardMessage()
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

		chText := "未設定（`/setup` または招待リンクから設定できます）"
		modeText := vrcitems.ImageModeSafe
		if subCfg != nil {
			chText = fmt.Sprintf("<#%s>", subCfg.ChannelID)
			modeText = subCfg.ImageMode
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
			sourceLines = append(sourceLines, fmt.Sprintf("- **%s** (`%s`): 最終巡回 %s / 対象 %s", src.DisplayName(), src.ID(), lastCheck, totalItems))
		}
		b.editDeferred(e, fmt.Sprintf(
			"**通知先チャンネル**: %s\n**画像表示モード**: `%s`\n**監視ソース状態**:\n%s",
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
		b.editDeferred(e, fmt.Sprintf("✅ 画像表示モードを `%s` に変更しました。", policy))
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

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		return
	}
	if !hasManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ 通知設定を変更するには「サーバー管理」権限が必要です。").WithEphemeral(true))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := *e.GuildID()
	avatarURL := ""
	if self, ok := e.Client().Caches.SelfUser(); ok {
		avatarURL = self.EffectiveAvatarURL()
	}

	switch d := e.Data.(type) {
	case discord.ButtonInteractionData:
		switch d.CustomID() {
		case guildprofile.CustomIDEdit(vrcItemsProfilePrefix):
			// Open modal immediately without Defer.
			_ = e.Modal(guildprofile.BuildEditModal(vrcItemsProfilePrefix))
		case guildprofile.CustomIDAutoBio(vrcItemsProfilePrefix):
			if err := e.DeferUpdateMessage(); err != nil {
				return
			}
			notice, err := guildprofile.ApplyUpdate(ctx, e.Client().Rest, guildID, guildprofile.UpdateInput{
				Bio: func() *string { s := b.buildAutoBio(); return &s }(),
			})
			if err != nil {
				notice = "⚠️ " + err.Error()
			}
			if _, uErr := e.Client().Rest.UpdateInteractionResponse(
				e.ApplicationID(),
				e.Token(),
				discord.NewMessageUpdateV2(
					guildprofile.BuildCard(vrcItemsProfilePrefix, "vrc-items", avatarURL, b.buildAutoBio(), vrcItemsAccentColor, notice)...,
				),
			); uErr != nil {
				b.logger.Warn("failed to update vrc-items profile card after auto-bio", slog.Any("err", uErr))
			}
		}

	case discord.MenuActionItemInteractionData:
		switch {
		case vrcitems.IsCardOpenSetupCustomID(d.CustomID()):
			card := vrcitems.BuildSetupCardMessage()
			_ = e.CreateMessage(discord.NewMessageCreateV2(card.Components...).WithEphemeral(true))
		case d.CustomID() == guildprofile.CustomIDReset(vrcItemsProfilePrefix):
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
				discord.NewMessageUpdateV2(
					guildprofile.BuildCard(vrcItemsProfilePrefix, "vrc-items", avatarURL, b.buildAutoBio(), vrcItemsAccentColor, notice)...,
				),
			); uErr != nil {
				b.logger.Warn("failed to update vrc-items profile card after reset", slog.Any("err", uErr))
			}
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
		if b.onboarding != nil {
			b.onboarding.CancelPendingOnboarding(guildID)
		}

		if _, uErr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdateV2(
				discord.NewContainer(
					discord.NewTextDisplay("### ✅ 通知先チャンネルを設定しました"),
					discord.NewTextDisplay(fmt.Sprintf("通知先: <#%s>\n画像表示モード: `%s`", chID.String(), mode)),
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
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(fmt.Sprintf("✅ 画像表示モードを `%s` に設定しました。", policy)).WithEphemeral(true))
	}
}

func (b *Bot) handleModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		return
	}
	if e.Data.CustomID != guildprofile.CustomIDModal(vrcItemsProfilePrefix) {
		return
	}
	if !hasManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。").WithEphemeral(true))
		return
	}
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	in, err := guildprofile.ParseUpdateFromModal(ctx, e.Data, nil)
	if err != nil {
		_, _ = e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdate().WithContent("⚠️ "+err.Error()),
		)
		return
	}
	notice, err := guildprofile.ApplyUpdate(ctx, e.Client().Rest, *e.GuildID(), in)
	if err != nil {
		notice = "⚠️ " + err.Error()
	}
	avatarURL := ""
	if self, ok := e.Client().Caches.SelfUser(); ok {
		avatarURL = self.EffectiveAvatarURL()
	}
	_, _ = e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(
			guildprofile.BuildCard(vrcItemsProfilePrefix, "vrc-items", avatarURL, b.buildAutoBio(), vrcItemsAccentColor, notice)...,
		),
	)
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
						"`/mode` 非 NSFW チャンネルでの画像安全保護モードを切替\n"+
						"`/check` 手動チェックを実行（3分キャッシュ・サーバー管理権限が必要）\n"+
						"`/unregister` このサーバーへの通知配信を解除",
				),
			).WithExpanded(true),
			discord.NewCollapsibleItem(
				"サーバー設定",
				discord.NewTextDisplay(
					"`/profile` このサーバー専用の名前・アイコン・バナー・自己紹介を設定\n"+
						"※ 専用招待リンクから通知先チャンネルを選ぶだけでコマンド不要で導入できます。",
				),
			),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(vrcItemsAccentColor),
	}
}

func (b *Bot) handleHelp(e *events.ApplicationCommandInteractionCreate) {
	avatarURL := ""
	if self, ok := e.Client().Caches.SelfUser(); ok {
		avatarURL = self.EffectiveAvatarURL()
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(buildHelpComponents(avatarURL)...).WithEphemeral(true))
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
		return errors.New("⚠️ Discord REST クライアントが初期化されていません。")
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
		return errors.New("⚠️ テキストチャンネルまたはアナウンスチャンネルのみ選択できます（Forum/Media 等は非対応）。")
	}
	return nil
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
		b.logger.Warn("failed to edit deferred response", slog.Any("err", err))
	}
}

func clampRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= max-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

func joinLinesWithinLimit(header string, lines []string, maxRunes int) string {
	var b strings.Builder
	b.WriteString(header)
	used := utf8.RuneCountInString(header)
	for i, line := range lines {
		extra := utf8.RuneCountInString(line)
		if i > 0 {
			extra++
		}
		remNote := ""
		if i < len(lines)-1 {
			remNote = fmt.Sprintf("\n-# 他 %d 件", len(lines)-i)
		}
		if used+extra+utf8.RuneCountInString(remNote) > maxRunes {
			b.WriteString(fmt.Sprintf("\n-# 他 %d 件", len(lines)-i))
			break
		}
		if i > 0 {
			b.WriteByte('\n')
			used++
		}
		b.WriteString(line)
		used += utf8.RuneCountInString(line)
	}
	return b.String()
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
