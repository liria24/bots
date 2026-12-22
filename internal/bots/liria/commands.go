package liria

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/platform/store"
)

const (
	liriaProfilePrefix = "liria"
	liriaAccentColor   = 0x5865F2
)

func buildSlashCommands() []discord.ApplicationCommandCreate {
	cmds := []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "status",
			Description: "Botのステータス管理（オーナー専用）",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "set",
					Description: "Botのステータスを変更します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "message",
							Description: "ステータスメッセージ",
							Required:    true,
						},
						discord.ApplicationCommandOptionInt{
							Name:        "type",
							Description: "アクティビティ種別",
							Required:    false,
							Choices: []discord.ApplicationCommandOptionChoiceInt{
								{Name: "Playing", Value: int(discord.ActivityTypeGame)},
								{Name: "Listening", Value: int(discord.ActivityTypeListening)},
								{Name: "Watching", Value: int(discord.ActivityTypeWatching)},
								{Name: "Competing", Value: int(discord.ActivityTypeCompeting)},
							},
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "history",
					Description: "ステータス変更履歴を表示します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionInt{
							Name:        "limit",
							Description: "表示件数 (1-25)",
							Required:    false,
						},
					},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "whoami",
			Description: "あなたの権限レベルと管理可能なサービス一覧を確認します",
		},
		discord.SlashCommandCreate{
			Name:        "route",
			Description: "通知ルートを管理します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "add",
					Description: "サービス通知の送信先チャンネルを登録します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "service",
							Description: "サービスID (例: avatio, *)",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "topic",
							Description: "トピック名 (例: feedback, *)",
							Required:    true,
						},
						discord.ApplicationCommandOptionChannel{
							Name:         "channel",
							Description:  "送信先チャンネル",
							Required:     true,
							ChannelTypes: []discord.ChannelType{discord.ChannelTypeGuildText, discord.ChannelTypeGuildNews},
						},
						discord.ApplicationCommandOptionString{
							Name:        "webhook_url",
							Description: "相乗りチャンネル用の任意 Webhook URL",
							Required:    false,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "remove",
					Description: "通知ルートを削除します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "service",
							Description: "サービスID",
							Required:    true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "topic",
							Description: "トピック名",
							Required:    true,
						},
						discord.ApplicationCommandOptionChannel{
							Name:         "channel",
							Description:  "削除対象チャンネル（省略時は同サーバー内の該当ルート全削除）",
							Required:     false,
							ChannelTypes: []discord.ChannelType{discord.ChannelTypeGuildText, discord.ChannelTypeGuildNews},
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "設定されている通知ルート一覧を表示します",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "service",
							Description: "サービスIDで絞り込み",
							Required:    false,
						},
					},
				},
			},
		},
		discord.SlashCommandCreate{
			Name:        "test",
			Description: "テスト通知をキューに投入します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "service",
					Description: "サービスID",
					Required:    true,
				},
				discord.ApplicationCommandOptionString{
					Name:        "topic",
					Description: "トピック名",
					Required:    true,
				},
			},
		},
		guildprofile.BuildCommand(),
		discord.SlashCommandCreate{
			Name:        "help",
			Description: "Liria Bot のコマンド一覧を表示します",
		},
	}
	return guildguard.EnforceGuildOnlyCommands(cmds)
}

func (b *Bot) handleCommand(e *events.ApplicationCommandInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		b.replyEphemeral(e, "このコマンドはサーバー内でのみ利用できます。")
		return
	}

	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return
	}

	switch data.CommandName() {
	case "status":
		b.handleStatusCommand(e, data)
	case "whoami":
		b.handleWhoamiCommand(e)
	case "route":
		b.handleRouteCommand(e, data)
	case "test":
		b.handleTestCommand(e, data)
	case "profile":
		b.handleProfileCommand(e)
	case "help":
		b.handleHelpCommand(e)
	default:
		b.replyEphemeral(e, "不明なコマンドです。")
	}
}

func liriaAvatarURL(client *bot.Client) string {
	if client == nil {
		return ""
	}
	if self, ok := client.Caches.SelfUser(); ok {
		return self.EffectiveAvatarURL()
	}
	return ""
}

func liriaAutoBio() string {
	return guildprofile.ClampBio("マルチサービス通知ハブ Bot\n/route で通知ルート設定・/whoami で権限確認・/test で疎通確認")
}

func (b *Bot) handleProfileCommand(e *events.ApplicationCommandInteractionCreate) {
	member := e.Member()
	if member == nil || !authz.CanManageGuildRoute(member.Permissions) {
		b.replyEphemeral(e, "⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。")
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(
		guildprofile.BuildCard(liriaProfilePrefix, "Liria", liriaAvatarURL(e.Client()), liriaAutoBio(), liriaAccentColor, "")...,
	).WithEphemeral(true))
}

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("このコマンドはサーバー内でのみ利用できます。").WithEphemeral(true))
		return
	}
	member := e.Member()
	if member == nil || !authz.CanManageGuildRoute(member.Permissions) {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。").WithEphemeral(true))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildID := *e.GuildID()

	switch d := e.Data.(type) {
	case discord.ButtonInteractionData:
		switch d.CustomID() {
		case guildprofile.CustomIDEdit(liriaProfilePrefix):
			_ = e.Modal(guildprofile.BuildEditModal(liriaProfilePrefix))
		case guildprofile.CustomIDAutoBio(liriaProfilePrefix):
			if err := e.DeferUpdateMessage(); err != nil {
				return
			}
			bio := liriaAutoBio()
			notice, err := guildprofile.ApplyUpdate(ctx, e.Client().Rest, guildID, guildprofile.UpdateInput{Bio: &bio})
			if err != nil {
				notice = "⚠️ " + err.Error()
			}
			if _, uErr := e.Client().Rest.UpdateInteractionResponse(
				e.ApplicationID(),
				e.Token(),
				discord.NewMessageUpdateV2(
					guildprofile.BuildCard(liriaProfilePrefix, "Liria", liriaAvatarURL(e.Client()), liriaAutoBio(), liriaAccentColor, notice)...,
				),
			); uErr != nil {
				b.logger.Warn("failed to update liria profile card after auto-bio", slog.Any("err", uErr))
			}
		}
	case discord.MenuActionItemInteractionData:
		if d.CustomID() == guildprofile.CustomIDReset(liriaProfilePrefix) {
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
					guildprofile.BuildCard(liriaProfilePrefix, "Liria", liriaAvatarURL(e.Client()), liriaAutoBio(), liriaAccentColor, notice)...,
				),
			); uErr != nil {
				b.logger.Warn("failed to update liria profile card after reset", slog.Any("err", uErr))
			}
		}
	}
}

func (b *Bot) handleModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent("このコマンドはサーバー内でのみ利用できます。").WithEphemeral(true))
		return
	}
	if e.Data.CustomID != guildprofile.CustomIDModal(liriaProfilePrefix) {
		return
	}
	member := e.Member()
	if member == nil || !authz.CanManageGuildRoute(member.Permissions) {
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
	_, _ = e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(
			guildprofile.BuildCard(liriaProfilePrefix, "Liria", liriaAvatarURL(e.Client()), liriaAutoBio(), liriaAccentColor, notice)...,
		),
	)
}

func (b *Bot) handleStatusCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if !b.authz.IsOwner(e.User().ID) {
		b.replyEphemeral(e, "⛔ このコマンドはアプリケーションオーナー専用です。")
		return
	}
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}

	switch sub {
	case "set":
		msg := strings.TrimSpace(data.String("message"))
		if msg == "" || utf8.RuneCountInString(msg) > 128 {
			b.editDeferred(e, "⚠️ ステータスメッセージは 1〜128 文字で指定してください。")
			return
		}
		actType := int(discord.ActivityTypeGame)
		if t, ok := data.OptInt("type"); ok {
			actType = t
		}
		if err := b.saveAndApplyBotStatus(ctx, store.BotStatusEntry{
			BotName:      "liria",
			Message:      msg,
			ActivityType: actType,
			SetBy:        e.User().ID.String(),
		}); err != nil {
			if errors.Is(err, errStatusSaveFailed) {
				b.editDeferred(e, "❌ ステータスの保存に失敗しました。時間をおいて再度お試しください。")
			} else {
				b.editDeferred(e, "⚠️ ステータスは保存されましたが、反映に失敗しました。時間をおいて再度お試しください。")
			}
			return
		}
		b.editDeferred(e, fmt.Sprintf("✅ ステータスを更新しました: **%s** (`%s`)", msg, activityLabel(actType)))

	case "history":
		limit := 10
		if l, ok := data.OptInt("limit"); ok && l >= 1 && l <= 25 {
			limit = l
		}
		entries, err := b.store.ListBotStatuses(ctx, "liria", limit)
		if err != nil {
			b.logger.Error("failed to list bot status history", slog.Any("err", err))
			b.editDeferred(e, "❌ 履歴の取得に失敗しました。時間をおいて再度お試しください。")
			return
		}
		if len(entries) == 0 {
			b.editDeferred(e, "ステータス変更履歴はまだありません。")
			return
		}
		embed := discord.NewEmbed().
			WithTitle("📜 Bot ステータス履歴").
			WithColor(0x5865F2).
			WithTimestamp(time.Now().UTC())
		usedRunes := utf8.RuneCountInString("📜 Bot ステータス履歴")
		for i, ent := range entries {
			setBy := ent.SetBy
			if setBy != "" {
				setBy = "<@" + setBy + ">"
			} else {
				setBy = "system"
			}
			name := clampRunes(fmt.Sprintf("%s: %s", activityLabel(ent.ActivityType), ent.Message), 256)
			val := fmt.Sprintf("Set by: %s • <t:%d:R>", setBy, ent.CreatedAt.Unix())
			delta := utf8.RuneCountInString(name) + utf8.RuneCountInString(val)
			if usedRunes+delta > 5800 {
				embed = embed.WithFooter(fmt.Sprintf("他 %d 件省略", len(entries)-i), "")
				break
			}
			usedRunes += delta
			embed = embed.AddField(name, val, false)
		}
		if _, err := e.Client().Rest.UpdateInteractionResponse(e.ApplicationID(), e.Token(), discord.NewMessageUpdate().WithEmbeds(embed)); err != nil {
			b.logger.Warn("failed to update /status history response", slog.Any("err", err))
		}
	}
}

func (b *Bot) handleWhoamiCommand(e *events.ApplicationCommandInteractionCreate) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	isOwner, grants, err := b.authz.ListAuthorizedServices(ctx, e.User().ID)
	if err != nil {
		b.logger.Error("failed to load authorized services for /whoami", slog.Any("err", err))
		b.editDeferred(e, "❌ 権限情報の取得に失敗しました。時間をおいて再度お試しください。")
		return
	}
	tierLabel := "権限なし (Guest)"
	if isOwner {
		tierLabel = "Tier 1: Application Owner (全サービス・グローバルルート管理可能)"
	} else if len(grants) > 0 {
		tierLabel = "Tier 2: Service Admin (担当サービス管理可能)"
	}
	var lines []string
	if len(grants) > 0 {
		for _, g := range grants {
			lines = append(lines, fmt.Sprintf("- `%s` (rev %d, lease <t:%d:R>)", g.ServiceID, g.Revision, g.LeaseExpiresAt.Unix()))
		}
	} else if isOwner {
		lines = append(lines, "- 全サービス (`*`)")
	} else {
		lines = append(lines, "- なし（連携されたサービスの管理画面で Discord をリンクしてください）")
	}
	b.editDeferred(e, fmt.Sprintf("**権限ティア**: %s\n**管理可能サービス**:\n%s", tierLabel, strings.Join(lines, "\n")))
}

func (b *Bot) handleRouteCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sub := ""
	if data.SubCommandName != nil {
		sub = *data.SubCommandName
	}

	switch sub {
	case "add":
		svc := strings.TrimSpace(data.String("service"))
		topic := strings.TrimSpace(data.String("topic"))
		if !isValidRouteTopic(topic) {
			b.editDeferred(e, "⚠️ トピック名は英小文字・数字で始まり、英小文字・数字・`.`・`_`・`-` の 64 文字以内、または `*` を指定してください。")
			return
		}
		ch, ok := data.OptChannel("channel")
		if !ok || ch.ID == 0 {
			b.editDeferred(e, "⚠️ 送信先チャンネルが指定されていません。")
			return
		}
		_, allowed, err := b.authz.CanManageService(ctx, e.User().ID, svc)
		if err != nil || !allowed {
			b.editDeferred(e, fmt.Sprintf("⛔ サービス `%s` のルートを管理する権限がありません。", svc))
			return
		}
		member := e.Member()
		if member == nil || !authz.CanManageGuildRoute(member.Permissions) {
			b.editDeferred(e, "⛔ ルート先のサーバーで `サーバー管理 (ManageGuild)` 権限が必要です。")
			return
		}
		if svc != "*" && !(svc == "system" && b.authz.IsOwner(e.User().ID)) {
			if _, ok := b.registry.LookupByID(svc); !ok {
				b.editDeferred(e, fmt.Sprintf("⚠️ 未登録のサービスIDです: `%s`", svc))
				return
			}
		}

		guildID := *e.GuildID()
		rawWH, _ := data.OptString("webhook_url")
		webhookID, webhookToken, vErr := validateRouteTarget(ctx, e.Client().Rest, guildID, ch.ID, rawWH)
		if vErr != nil {
			b.logger.Warn("route target validation failed", slog.String("service_id", svc), slog.Any("err", vErr))
			b.editDeferred(e, "⚠️ 指定されたチャンネルまたは Webhook URL が無効です。設定を確認して再度お試しください。")
			return
		}

		saved, err := b.store.UpsertNotificationRoute(ctx, store.NotificationRoute{
			ServiceID:    svc,
			Topic:        topic,
			GuildID:      guildID.String(),
			ChannelID:    ch.ID.String(),
			WebhookID:    webhookID,
			WebhookToken: webhookToken,
			CreatedBy:    e.User().ID.String(),
		})
		if err != nil {
			b.logger.Error("failed to upsert notification route", slog.String("service_id", svc), slog.Any("err", err))
			b.editDeferred(e, "❌ ルート登録に失敗しました。時間をおいて再度お試しください。")
			return
		}
		whNote := ""
		if saved.WebhookID != "" {
			whNote = "（Webhook ペルソナ配信有効）"
		}
		b.editDeferred(e, fmt.Sprintf("✅ 通知ルートを登録しました: `%s` / `%s` → <#%s> %s", saved.ServiceID, saved.Topic, saved.ChannelID, whNote))

	case "remove":
		svc := strings.TrimSpace(data.String("service"))
		topic := strings.TrimSpace(data.String("topic"))
		_, allowed, err := b.authz.CanManageService(ctx, e.User().ID, svc)
		if err != nil || !allowed {
			b.editDeferred(e, fmt.Sprintf("⛔ サービス `%s` のルートを削除する権限がありません。", svc))
			return
		}
		member := e.Member()
		if member == nil || !authz.CanManageGuildRoute(member.Permissions) {
			b.editDeferred(e, "⛔ サーバー管理権限が必要です。")
			return
		}
		chID := ""
		if ch, ok := data.OptChannel("channel"); ok && ch.ID != 0 {
			chID = ch.ID.String()
		}
		n, err := b.store.DeleteNotificationRoute(ctx, svc, topic, e.GuildID().String(), chID)
		if err != nil {
			b.logger.Error("failed to delete notification route", slog.String("service_id", svc), slog.Any("err", err))
			b.editDeferred(e, "❌ ルート削除に失敗しました。時間をおいて再度お試しください。")
			return
		}
		b.editDeferred(e, fmt.Sprintf("🗑️ %d 件の通知ルートを削除しました (`%s` / `%s`)。", n, svc, topic))

	case "list":
		svcFilter, _ := data.OptString("service")
		svcFilter = strings.TrimSpace(svcFilter)
		if svcFilter != "" {
			_, allowed, _ := b.authz.CanManageService(ctx, e.User().ID, svcFilter)
			if !allowed {
				b.editDeferred(e, "⛔ 指定したサービスを参照する権限がありません。")
				return
			}
		}
		routes, err := b.store.ListNotificationRoutes(ctx, svcFilter)
		if err != nil {
			b.logger.Error("failed to list notification routes", slog.String("service_id", svcFilter), slog.Any("err", err))
			b.editDeferred(e, "❌ ルート取得に失敗しました。時間をおいて再度お試しください。")
			return
		}
		visible := filterVisibleRoutes(ctx, b.authz, e.User().ID, *e.GuildID(), routes)
		var lines []string
		for _, r := range visible {
			wh := ""
			if r.WebhookID != "" {
				wh = " [webhook]"
			}
			lines = append(lines, fmt.Sprintf("- `%s` / `%s` → <#%s>%s", r.ServiceID, r.Topic, r.ChannelID, wh))
		}
		if len(lines) == 0 {
			b.editDeferred(e, "閲覧可能な通知ルートはありません。")
			return
		}
		b.editDeferred(e, joinLinesWithinLimit("**通知ルート一覧**:\n", lines, 2000))
	}
}

type routeValidationRest interface {
	GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error)
	GetWebhookWithToken(webhookID snowflake.ID, webhookToken string, opts ...rest.RequestOpt) (discord.Webhook, error)
}

func validateRouteTarget(
	ctx context.Context,
	rc routeValidationRest,
	guildID snowflake.ID,
	channelID snowflake.ID,
	rawWebhookURL string,
) (string, string, error) {
	if guildID == 0 || channelID == 0 {
		return "", "", errors.New("送信先チャンネルが不正です。")
	}
	if rc == nil {
		return "", "", errors.New("Discord REST クライアントが初期化されていません。")
	}
	ch, err := rc.GetChannel(channelID, rest.WithCtx(ctx))
	if err != nil {
		return "", "", fmt.Errorf("チャンネル情報の取得に失敗しました: %w", err)
	}
	guildCh, ok := ch.(discord.GuildChannel)
	if !ok || guildCh.GuildID() != guildID {
		return "", "", errors.New("このサーバーに属するチャンネルのみ指定できます。")
	}
	if ch.Type() != discord.ChannelTypeGuildText && ch.Type() != discord.ChannelTypeGuildNews {
		return "", "", errors.New("テキストチャンネルまたはアナウンスチャンネルを指定してください。")
	}

	if strings.TrimSpace(rawWebhookURL) == "" {
		return "", "", nil
	}
	widStr, wtok, wErr := parseDiscordWebhookURL(rawWebhookURL)
	if wErr != nil {
		return "", "", fmt.Errorf("webhook_url が不正です: %w", wErr)
	}
	wid, err := snowflake.Parse(widStr)
	if err != nil {
		return "", "", errors.New("webhook_url の ID が不正です。")
	}
	wh, err := rc.GetWebhookWithToken(wid, wtok, rest.WithCtx(ctx))
	if err != nil {
		return "", "", fmt.Errorf("webhook_url の検証に失敗しました: %w", err)
	}
	var whGuildID, whChannelID snowflake.ID
	switch w := wh.(type) {
	case discord.IncomingWebhook:
		whGuildID = w.GuildID
		whChannelID = w.ChannelID
	case *discord.IncomingWebhook:
		if w != nil {
			whGuildID = w.GuildID
			whChannelID = w.ChannelID
		}
	default:
		return "", "", errors.New("webhook_url は Incoming Webhook のみ指定できます。")
	}
	if whGuildID != guildID || whChannelID != channelID {
		return "", "", errors.New("webhook_url はこのサーバー内の指定チャンネルに属している必要があります。")
	}
	return widStr, wtok, nil
}

func filterVisibleRoutes(
	ctx context.Context,
	az *authz.Authorizer,
	userID snowflake.ID,
	guildID snowflake.ID,
	routes []store.NotificationRoute,
) []store.NotificationRoute {
	if az != nil && az.IsOwner(userID) {
		return routes
	}
	guildStr := guildID.String()
	visible := make([]store.NotificationRoute, 0, len(routes))
	for _, r := range routes {
		if r.GuildID != guildStr {
			continue
		}
		if az == nil {
			continue
		}
		_, allowed, err := az.CanManageService(ctx, userID, r.ServiceID)
		if err != nil || !allowed {
			continue
		}
		visible = append(visible, r)
	}
	return visible
}

func (b *Bot) handleTestCommand(e *events.ApplicationCommandInteractionCreate, data discord.SlashCommandInteractionData) {
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	svc := strings.TrimSpace(data.String("service"))
	topic := strings.TrimSpace(data.String("topic"))
	_, allowed, err := b.authz.CanManageService(ctx, e.User().ID, svc)
	if err != nil || !allowed {
		b.editDeferred(e, fmt.Sprintf("⛔ サービス `%s` のテスト通知を送信する権限がありません。", svc))
		return
	}
	if svc == "system" && b.authz.IsOwner(e.User().ID) {
		jobID, enqErr := b.dispatcher.EnqueueSystemAlert(
			"system",
			"info",
			"テスト通知",
			fmt.Sprintf("<@%s> から `/test` によりキュー投入されました。", e.User().ID.String()),
		)
		if enqErr != nil {
			b.logger.Error("failed to enqueue system test alert", slog.Any("err", enqErr))
			b.editDeferred(e, "❌ テスト通知のキュー投入に失敗しました。時間をおいて再度お試しください。")
			return
		}
		b.editDeferred(e, fmt.Sprintf("✅ テスト通知をキューへ積みました (`%s`)。", jobID))
		return
	}
	profile, ok := b.registry.LookupByID(svc)
	if !ok {
		b.editDeferred(e, fmt.Sprintf("⚠️ 未登録のサービスIDです: `%s`", svc))
		return
	}
	jobID, err := b.dispatcher.Enqueue(profile, NotificationPayload{
		Topic:    topic,
		Severity: "info",
		Title:    "テスト通知",
		Body:     fmt.Sprintf("<@%s> から `/test` によりキュー投入されました。", e.User().ID.String()),
	})
	if err != nil {
		b.logger.Error("failed to enqueue test notification", slog.String("service_id", svc), slog.Any("err", err))
		b.editDeferred(e, "❌ テスト通知のキュー投入に失敗しました。時間をおいて再度お試しください。")
		return
	}
	b.editDeferred(e, fmt.Sprintf("✅ テスト通知をキューへ積みました (`%s`)。", jobID))
}

func (b *Bot) handleHelpCommand(e *events.ApplicationCommandInteractionCreate) {
	embed := discord.NewEmbed().
		WithTitle("📚 Liria Notification Hub").
		WithDescription("マルチサービス通知ハブ（オーナー／認可サービス管理者限定）").
		WithColor(0x5865F2).
		AddField("`/whoami`", "自身の RBAC 権限ティアと管理可能サービスを表示します。", false).
		AddField("`/route add|remove|list`", "サービス・トピック別の通知チャンネル／Webhook ルートを設定します。", false).
		AddField("`/test`", "指定サービス・トピックのテスト通知を非同期キューへ送信します。", false).
		AddField("`/profile`", "このサーバー専用の名前・アイコン・バナー・自己紹介を設定します。", false).
		AddField("`/status set|history`", "（オーナー限定）Bot ステータスの変更と履歴表示を行います。", false)
	_ = e.CreateMessage(discord.NewMessageCreate().WithEmbeds(embed).WithEphemeral(true))
}

var (
	errStatusSaveFailed     = errors.New("status save failed")
	errStatusPresenceFailed = errors.New("status presence failed")
)

func isValidRouteTopic(topic string) bool {
	return topic == "*" || topicPattern.MatchString(topic)
}

func (b *Bot) saveAndApplyBotStatus(ctx context.Context, entry store.BotStatusEntry) error {
	if _, err := b.store.SaveBotStatus(ctx, entry); err != nil {
		b.logger.Error("failed to save bot status", slog.Any("err", err))
		return fmt.Errorf("%w: %w", errStatusSaveFailed, err)
	}
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if err := b.applyPresence(ctx, client, entry.Message, entry.ActivityType); err != nil {
		b.logger.Error("failed to apply bot presence after save", slog.Any("err", err))
		return fmt.Errorf("%w: %w", errStatusPresenceFailed, err)
	}
	return nil
}

func (b *Bot) applyPresence(ctx context.Context, client *bot.Client, message string, actType int) error {
	if client == nil {
		return nil
	}
	var opt gateway.PresenceOpt
	switch discord.ActivityType(actType) {
	case discord.ActivityTypeListening:
		opt = gateway.WithListeningActivity(message)
	case discord.ActivityTypeWatching:
		opt = gateway.WithWatchingActivity(message)
	case discord.ActivityTypeCompeting:
		opt = gateway.WithCompetingActivity(message)
	default:
		opt = gateway.WithPlayingActivity(message)
	}
	return client.SetPresence(ctx, opt, gateway.WithOnlineStatus(discord.OnlineStatusOnline))
}

func activityLabel(actType int) string {
	switch discord.ActivityType(actType) {
	case discord.ActivityTypeListening:
		return "Listening"
	case discord.ActivityTypeWatching:
		return "Watching"
	case discord.ActivityTypeCompeting:
		return "Competing"
	default:
		return "Playing"
	}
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
			extra++ // '\n'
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

func parseDiscordWebhookURL(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", err
	}
	if u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("無効な webhook URL 形式です")
	}
	host := strings.ToLower(u.Host)
	if u.Scheme != "https" || (host != "discord.com" && host != "ptb.discord.com" && host != "canary.discord.com") {
		return "", "", errors.New("discord.com の https URL を指定してください")
	}
	if !strings.HasPrefix(u.Path, "/") || strings.Contains(u.Path, "..") || strings.Contains(u.Path, "//") {
		return "", "", errors.New("無効な webhook パスです")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	var wid, wtok string
	switch len(parts) {
	case 4:
		if parts[0] != "api" || parts[1] != "webhooks" {
			return "", "", errors.New("無効な webhook パスです")
		}
		wid, wtok = parts[2], parts[3]
	case 5:
		if parts[0] != "api" || !isAPIVersionSegment(parts[1]) || parts[2] != "webhooks" {
			return "", "", errors.New("無効な webhook パスです")
		}
		wid, wtok = parts[3], parts[4]
	default:
		return "", "", errors.New("無効な webhook パスです")
	}
	if _, err := snowflake.Parse(wid); err != nil || !isValidWebhookToken(wtok) {
		return "", "", errors.New("無効な webhook ID またはトークンです")
	}
	return wid, wtok, nil
}

func isAPIVersionSegment(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func isValidWebhookToken(tok string) bool {
	if len(tok) == 0 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}
