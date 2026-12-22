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
	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
)

func (b *Bot) handleDictAddOpen(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	page, _ := strconv.Atoi(strings.TrimPrefix(customID, ttsui.CustomIDDictAddPrefix))
	canManage := hasManageGuild(e.Member())
	if !canManage {
		guildStr := e.GuildID().String()
		cfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for dict add", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		if !cfg.AllowMemberDict {
			b.replyComponentEphemeral(e, errMsgDictPerm)
			return
		}
	}
	_ = e.Modal(ttsui.BuildDictAddModal(page, canManage))
}

func (b *Bot) handleDictRemoveOpen(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	page, _ := strconv.Atoi(strings.TrimPrefix(customID, ttsui.CustomIDDictRemovePrefix))
	canManage := hasManageGuild(e.Member())
	if !canManage {
		guildStr := e.GuildID().String()
		cfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
		if err != nil {
			b.logger.Error("failed to load guild settings for dict remove", slog.String("guild_id", guildStr), slog.Any("err", err))
			b.replyComponentEphemeral(e, errMsgGenericLoad)
			return
		}
		if !cfg.AllowMemberDict {
			b.replyComponentEphemeral(e, errMsgDictPerm)
			return
		}
	}
	_ = e.Modal(ttsui.BuildDictRemoveModal(page))
}

func (b *Bot) handleDictPage(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	page, err := strconv.Atoi(strings.TrimPrefix(customID, ttsui.CustomIDDictPagePrefix))
	if err != nil {
		page = 0
	}
	b.updateDictListPage(ctx, e, e.GuildID().String(), page, hasManageGuild(e.Member()), "")
}

func (b *Bot) handleDictRefresh(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	page, err := strconv.Atoi(strings.TrimPrefix(customID, ttsui.CustomIDDictRefreshPrefix))
	if err != nil {
		page = 0
	}
	b.updateDictListPage(ctx, e, e.GuildID().String(), page, hasManageGuild(e.Member()), "🔄 一覧を更新しました。")
}

func (b *Bot) updateDictListPage(ctx context.Context, e *events.ComponentInteractionCreate, guildStr string, page int, canManage bool, notice string) {
	guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings for dict page", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to list dict entries", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericList)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(ttsui.BuildDictListComponents(toDictEntryViews(entries), page, canManage, guildCfg.AllowMemberDict, notice)...))
}

func (b *Bot) handleDictAddModalSubmit(e *events.ModalSubmitInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	canManage := hasManageGuild(e.Member())

	guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings on dict add modal", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericLoad)
		return
	}
	if !canManage && !guildCfg.AllowMemberDict {
		b.replyModalEphemeral(e, errMsgDictPerm)
		return
	}
	page, _ := strconv.Atoi(strings.TrimPrefix(e.Data.CustomID, ttsui.CustomIDModalDictAddPrefix))
	pattern := strings.TrimSpace(e.Data.Text("pattern"))
	replacement := e.Data.Text("replacement")
	isRegex := false
	priority := 100
	if canManage {
		isRegex, _ = e.Data.OptBool("is_regex")
		if pRaw := strings.TrimSpace(e.Data.Text("priority")); pRaw != "" {
			p, err := strconv.Atoi(pRaw)
			if err != nil || p < 0 || p > 1000 {
				b.replyModalEphemeral(e, "⚠️ 優先度は `0` 〜 `1000` の整数で入力してください。")
				return
			}
			priority = p
		}
	} else if existing, err := b.store.ListTTSDictEntries(ctx, guildStr); err == nil {
		for _, ent := range existing {
			if !ent.IsRegex && ent.Pattern == pattern {
				priority = ent.Priority
				break
			}
		}
	}

	saved, err := b.saveDictEntry(ctx, guildStr, userStr, pattern, replacement, isRegex, priority)
	if err != nil {
		b.replyModalEphemeral(e, err.Error())
		return
	}
	kind := "単語"
	if saved.IsRegex {
		kind = "正規表現"
	}
	notice := fmt.Sprintf("✅ 辞書に登録しました（`#%d` / %s）: `%s` → `%s`", saved.EntryID, kind, saved.Pattern, saved.Replacement)
	entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.replyModalEphemeral(e, notice)
		return
	}
	b.respondModalCardUpdate(e, ttsui.BuildDictListComponents(toDictEntryViews(entries), page, canManage, guildCfg.AllowMemberDict, notice))
}

func (b *Bot) handleDictRemoveModalSubmit(e *events.ModalSubmitInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	canManage := hasManageGuild(e.Member())

	guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings on dict remove modal", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericLoad)
		return
	}
	if !canManage && !guildCfg.AllowMemberDict {
		b.replyModalEphemeral(e, errMsgDictPerm)
		return
	}
	page, _ := strconv.Atoi(strings.TrimPrefix(e.Data.CustomID, ttsui.CustomIDModalDictRemovePrefix))
	rawTarget := strings.TrimSpace(e.Data.Text("target"))
	entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to list dict entries on remove modal", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericList)
		return
	}
	target, errMsg := b.resolveDictRemovalTarget(entries, rawTarget, canManage)
	if errMsg != "" {
		b.replyModalEphemeral(e, errMsg)
		return
	}
	if target == nil {
		b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 該当する辞書エントリが見つかりませんでした: `%s`", rawTarget))
		return
	}
	removed, found, err := b.removeDictEntry(ctx, guildStr, target.EntryID)
	if err != nil {
		b.logger.Error("failed to remove dict entry from modal", slog.String("guild_id", guildStr), slog.Int64("entry_id", target.EntryID), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericDelete)
		return
	}
	if !found {
		b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 該当する辞書エントリが見つかりませんでした: `%s`", rawTarget))
		return
	}
	notice := fmt.Sprintf("🗑️ 辞書エントリ `#%d` を削除しました。", target.EntryID)
	if removed != nil {
		notice = fmt.Sprintf("🗑️ 辞書エントリ `#%d`（`%s` → `%s`）を削除しました。", removed.EntryID, removed.Pattern, removed.Replacement)
	}
	updatedEntries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.replyModalEphemeral(e, notice)
		return
	}
	b.respondModalCardUpdate(e, ttsui.BuildDictListComponents(toDictEntryViews(updatedEntries), page, canManage, guildCfg.AllowMemberDict, notice))
}
