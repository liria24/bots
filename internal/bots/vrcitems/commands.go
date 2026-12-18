package vrcitemsbot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/vrcitems"
)

func buildSlashCommands() []discord.ApplicationCommandCreate {
	cmds := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "vrc-items",
			Description: "VRChat 新着アイテム通知の管理・設定",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "setup",
					Description: "このサーバーの通知チャンネル設定カードを表示します",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "status",
					Description: "現在の通知設定と巡回状態を表示します",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "check",
					Description: "BOOTH の新着アイテムを手動チェックします（ManageGuild限定・3分キャッシュ）",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "unregister",
					Description: "このサーバーへの通知配信を解除します",
				},
				discord.ApplicationCommandOptionSubCommand{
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
				discord.ApplicationCommandOptionSubCommandGroup{
					Name:        "blocklist",
					Description: "ショップ／商品ID単位の配信除外リスト管理（オーナー専用）",
					Options: []discord.ApplicationCommandOptionSubCommand{
						{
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
									Name:        "reason",
									Description: "理由（任意）",
									Required:    false,
								},
							},
						},
						{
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
							},
						},
						{
							Name:        "list",
							Description: "配信除外リストを表示します",
						},
					},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "vrc-items Bot の使い方とコマンド一覧を表示します",
		},
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
}

func (b *Bot) handleCommand(e *events.ApplicationCommandInteractionCreate) {
	if e.GuildID() == nil || *e.GuildID() == 0 {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("このコマンドはサーバー内でのみ実行できます。").WithEphemeral(true))
		return
	}
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}
	switch data.CommandName() {
	case "vrc-items":
		b.handleVRCItemsCommand(e, data)
	case "help":
		b.handleHelp(e)
	}
}

func (b *Bot) handleVRCItemsCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	group := ""
	if data.SubCommandGroupName != nil {
		group = *data.SubCommandGroupName
	}
	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}

	if group == "blocklist" {
		if !b.authz.IsOwner(e.User().ID) {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ ブロックリスト管理はオーナー専用です。").WithEphemeral(true))
			return
		}
		b.handleBlocklistCommand(e, sub, data)
		return
	}

	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	guildID := e.GuildID().String()

	switch sub {
	case "setup":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 通知設定を変更するには `サーバー管理 (ManageGuild)` 権限が必要です。")
			return
		}
		card := vrcitems.BuildSetupCardMessage()
		_, _ = e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdate().WithEmbeds(card.Embeds...).WithComponents(card.Components...),
		)

	case "status":
		subCfg, err := b.store.GetSubscription(ctx, guildID)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("設定の取得に失敗しました: %v", err))
			return
		}
		state, _ := b.store.GetSourceState(ctx, "booth")

		chText := "未設定（`/vrc-items setup` または招待リンクから設定できます）"
		modeText := vrcitems.ImageModeSafe
		if subCfg != nil {
			chText = fmt.Sprintf("<#%s>", subCfg.ChannelID)
			modeText = subCfg.ImageMode
		}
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
		b.editDeferred(e, fmt.Sprintf(
			"**通知先チャンネル**: %s\n**画像表示モード**: `%s`\n**最終巡回**: %s\n**BOOTH VRChat 対象件数**: %s",
			chText, modeText, lastCheck, totalItems,
		))

	case "check":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 手動チェックは `サーバー管理 (ManageGuild)` 権限を持つメンバーのみ実行できます。")
			return
		}
		if b.poller == nil {
			b.editDeferred(e, "ポーラーが初期化されていません。")
			return
		}
		summary, err := b.poller.CheckNow(ctx)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("❌ チェック中にエラーが発生しました: %v", err))
			return
		}
		cacheNote := ""
		if summary.Cached {
			cacheNote = "（3分以内キャッシュ応答）"
		}
		dryNote := ""
		if summary.DryRun {
			dryNote = " [DRY-RUN]"
		}
		b.editDeferred(e, fmt.Sprintf(
			"✅ チェック完了%s%s: 取得 %d 件 / 新着 %d 件",
			cacheNote, dryNote, summary.FetchedCount, summary.NewCount,
		))

	case "unregister":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 解除には `サーバー管理 (ManageGuild)` 権限が必要です。")
			return
		}
		deleted, err := b.store.DeleteSubscriptionByGuild(ctx, guildID)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("解除に失敗しました: %v", err))
			return
		}
		if !deleted {
			b.editDeferred(e, "このサーバーには通知チャンネルが登録されていません。")
			return
		}
		b.editDeferred(e, "🗑️ このサーバーの通知設定を解除しました。")

	case "mode":
		if !hasManageGuild(e.Member()) {
			b.editDeferred(e, "⛔ 変更には `サーバー管理 (ManageGuild)` 権限が必要です。")
			return
		}
		policy := data.String("policy")
		if !vrcitems.IsValidImageMode(policy) {
			b.editDeferred(e, "⚠️ 無効な画像表示モードです。")
			return
		}
		updated, err := b.store.SetSubscriptionImageMode(ctx, guildID, policy, time.Now().UTC())
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("更新に失敗しました: %v", err))
			return
		}
		if !updated {
			b.editDeferred(e, "⚠️ 先に `/vrc-items setup` で通知チャンネルを登録してください。")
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
		reason, _ := data.OptString("reason")
		if err := b.store.AddBlocklistEntry(ctx, store.BlocklistEntry{
			Kind:     kind,
			SourceID: "booth",
			TargetID: target,
			Reason:   reason,
		}); err != nil {
			b.editDeferred(e, fmt.Sprintf("追加に失敗しました: %v", err))
			return
		}
		b.editDeferred(e, fmt.Sprintf("✅ ブロックリストに追加しました: `%s` / `%s`", kind, target))

	case "remove":
		kind := data.String("kind")
		target := strings.TrimSpace(data.String("target_id"))
		removed, err := b.store.RemoveBlocklistEntry(ctx, kind, "booth", target)
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("削除に失敗しました: %v", err))
			return
		}
		if !removed {
			b.editDeferred(e, "該当エントリが見つかりませんでした。")
			return
		}
		b.editDeferred(e, fmt.Sprintf("🗑️ ブロックリストから削除しました: `%s` / `%s`", kind, target))

	case "list":
		entries, err := b.store.ListBlocklist(ctx, "")
		if err != nil {
			b.editDeferred(e, fmt.Sprintf("一覧取得に失敗しました: %v", err))
			return
		}
		if len(entries) == 0 {
			b.editDeferred(e, "ブロックリストは空です。")
			return
		}
		var lines []string
		for _, ent := range entries {
			lines = append(lines, fmt.Sprintf("- [%s] `%s:%s` %s", ent.Kind, ent.SourceID, ent.TargetID, ent.Reason))
		}
		b.editDeferred(e, "**ブロックリスト**:\n"+strings.Join(lines, "\n"))
	}
}

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if e.GuildID() == nil || *e.GuildID() == 0 {
		return
	}
	if !hasManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ 通知設定を変更するには `サーバー管理 (ManageGuild)` 権限が必要です。").WithEphemeral(true))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := *e.GuildID()

	switch d := e.Data.(type) {
	case discord.ChannelSelectMenuInteractionData:
		if d.CustomID() != vrcitems.CustomIDSetupChannel || len(d.Values) == 0 {
			return
		}
		chID := d.Values[0]
		ch, err := e.Client().Rest.GetChannel(chID, rest.WithCtx(ctx))
		if err != nil {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⚠️ チャンネル情報の取得に失敗しました。").WithEphemeral(true))
			return
		}
		if !vrcitems.IsAllowedNotificationChannelType(ch.Type()) {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⚠️ テキストチャンネルまたはアナウンスチャンネルのみ選択できます（Forum/Media 等は非対応）。").WithEphemeral(true))
			return
		}

		existing, _ := b.store.GetSubscription(ctx, guildID.String())
		mode := vrcitems.ImageModeSafe
		if existing != nil && vrcitems.IsValidImageMode(existing.ImageMode) {
			mode = existing.ImageMode
		}
		if _, err := b.store.UpsertSubscription(ctx, store.Subscription{
			GuildID:   guildID.String(),
			ChannelID: chID.String(),
			Sources:   []string{"booth"},
			ImageMode: mode,
		}); err != nil {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent(fmt.Sprintf("保存に失敗しました: %v", err)).WithEphemeral(true))
			return
		}
		b.onboarding.CancelPendingOnboarding(guildID)

		_ = e.UpdateMessage(discord.NewMessageUpdate().WithContent(fmt.Sprintf("✅ 通知先を <#%s> に設定しました（画像モード: `%s`）。", chID.String(), mode)))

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
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent(fmt.Sprintf("更新に失敗しました: %v", err)).WithEphemeral(true))
			return
		}
		if !updated {
			_ = e.CreateMessage(discord.NewMessageCreate().WithContent("先に上のメニューから通知先チャンネルを選択してください。").WithEphemeral(true))
			return
		}
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(fmt.Sprintf("✅ 画像表示モードを `%s` に設定しました。", policy)).WithEphemeral(true))
	}
}

func (b *Bot) handleHelp(e *events.ApplicationCommandInteractionCreate) {
	embed := discord.NewEmbed().
		WithTitle("🛍️ vrc-items Help").
		WithDescription("VRChat 新着アイテムをリアルタイムで通知する公開 Bot です。").
		WithColor(0xFC4D50).
		AddField("導入方法（ゼロコマンド）", "専用招待リンクから通知先チャンネルを選ぶだけで自動設定されます。", false).
		AddField("`/vrc-items setup`", "セットアップカードを再表示します（ManageGuild 限定）。", false).
		AddField("`/vrc-items status`", "通知チャンネル・最終巡回時刻・総件数を確認します。", false).
		AddField("`/vrc-items mode`", "非 NSFW チャンネルでの画像安全保護モードを切り替えます。", false).
		AddField("`/vrc-items check` / `unregister`", "手動チェック（3分キャッシュ）や配信解除を行います。", false)
	_ = e.CreateMessage(discord.NewMessageCreate().WithEmbeds(embed).WithEphemeral(true))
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
