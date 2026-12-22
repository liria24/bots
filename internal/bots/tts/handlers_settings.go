package tts

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/speech"
)

func (b *Bot) handleSettingsEditOpen(e *events.ComponentInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyComponentEphemeral(e, errMsgManageRequired)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings for modal", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	voiceOpts := b.buildVoiceSelectOptions(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	_ = e.Modal(ttsui.BuildSettingsEditModal(toGuildSettingsView(cfg), voiceOpts))
}

func (b *Bot) handleSettingsOpenProfile(e *events.ComponentInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyComponentEphemeral(e, errMsgManageRequired)
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(
		guildprofile.BuildCard(ttsProfilePrefix, "TTS 読み上げ", botAvatarURL(e.Client()), b.buildAutoBio(), ttsui.AccentColor, "")...,
	).WithEphemeral(true))
}

func (b *Bot) handleProfileComponent(e *events.ComponentInteractionCreate) {
	customID, _ := componentCustomID(e)
	b.profileHandler().HandleComponent(e, *e.GuildID(), customID, hasManageGuild(e.Member()))
}

func (b *Bot) handleProfileModalSubmit(e *events.ModalSubmitInteractionCreate) {
	b.profileHandler().HandleModalSubmit(e, *e.GuildID(), hasManageGuild(e.Member()))
}

func (b *Bot) handleSettingsToggleProvider(e *events.ComponentInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyComponentEphemeral(e, errMsgManageRequired)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.switchGuildProviderFromComponent(ctx, e, "", true)
}

func (b *Bot) handleSettingsSelectProvider(e *events.ComponentInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyComponentEphemeral(e, errMsgManageRequired)
		return
	}
	d, ok := e.Data.(discord.StringSelectMenuInteractionData)
	if !ok || len(d.Values) == 0 {
		return
	}
	if !isValidProvider(d.Values[0]) {
		b.replyComponentEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.switchGuildProviderFromComponent(ctx, e, d.Values[0], false)
}

func (b *Bot) switchGuildProviderFromComponent(ctx context.Context, e *events.ComponentInteractionCreate, target string, toggleNext bool) {
	guildStr := e.GuildID().String()
	cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings for provider switch", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	if toggleNext {
		target = ttsui.NextProvider(cfg.DefaultProvider)
	}
	applyGuildProviderSwitch(&cfg, target)
	if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
		b.logger.Error("failed to switch guild provider", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericSave)
		return
	}
	b.invalidateGuildSettings(guildStr)
	notice := fmt.Sprintf("✅ サーバー既定エンジンを `%s` に切り替えました。", ttsui.FormatProviderName(cfg.DefaultProvider))
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, notice)...))
}

func (b *Bot) handleSettingsSelectVoice(e *events.ComponentInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyComponentEphemeral(e, errMsgManageRequired)
		return
	}
	d, ok := e.Data.(discord.StringSelectMenuInteractionData)
	if !ok || len(d.Values) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings for select", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	targetProvider := cfg.DefaultProvider
	if d.CustomID() == ttsui.CustomIDSettingsSelectSpeaker {
		targetProvider = speech.ProviderVoicevox
		cfg.DefaultProvider = speech.ProviderVoicevox
	}
	voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(targetProvider, d.Values[0])
	if err != nil {
		b.replyComponentEphemeral(e, "⚠️ "+err.Error())
		return
	}
	if targetProvider == speech.ProviderVoicevox {
		cfg.StyleID = styleID
	} else {
		cfg.DefaultVoiceID = voiceID
	}
	if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
		b.logger.Error("failed to save guild settings from select", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericSave)
		return
	}
	b.invalidateGuildSettings(guildStr)
	notice := fmt.Sprintf("✅ サーバー既定の声を **%s** に変更しました。", voiceLabel)
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, notice)...))
}

func (b *Bot) handleSettingsEditModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if !hasManageGuild(e.Member()) {
		b.replyModalEphemeral(e, errMsgManageRequired)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildID := *e.GuildID()
	guildStr := guildID.String()

	cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings on modal submit", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericLoad)
		return
	}
	origProvider := cfg.DefaultProvider
	if prov, ok := e.Data.OptRadioGroupValue("provider"); ok {
		if !isValidProvider(prov) {
			b.replyModalEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
			return
		}
		applyGuildProviderSwitch(&cfg, prov)
	}
	if vals, ok := e.Data.OptStringValues("voice"); ok && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" && cfg.DefaultProvider == origProvider {
		vID, sID, _, parseErr := b.parseVoiceSelection(cfg.DefaultProvider, strings.TrimSpace(vals[0]))
		if parseErr != nil {
			b.replyModalEphemeral(e, "⚠️ "+parseErr.Error())
			return
		}
		if cfg.DefaultProvider == speech.ProviderVoicevox {
			cfg.StyleID = sID
		} else {
			cfg.DefaultVoiceID = vID
		}
	}
	speedRaw := strings.TrimSpace(e.Data.Text("speed"))
	speed, err := strconv.ParseFloat(speedRaw, 64)
	if err != nil || !isFiniteFloat(speed) || speed < speech.MinSpeedScale || speed > speech.MaxSpeedScale {
		b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 既定の読み上げ速度は `%.2f` 〜 `%.2f` の数値で入力してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
		return
	}
	volRaw := strings.TrimSpace(e.Data.Text("volume"))
	vol, err := strconv.Atoi(volRaw)
	if err != nil || vol < speech.MinVolumePercent || vol > speech.MaxVolumePercent {
		b.replyModalEphemeral(e, fmt.Sprintf("⚠️ サーバー音量は `%d` 〜 `%d` の整数で入力してください。", speech.MinVolumePercent, speech.MaxVolumePercent))
		return
	}
	cfg.SpeedScale = speed
	cfg.VolumePercent = vol

	selectedOpts, _ := e.Data.OptCheckboxGroupValues("options")
	cfg.AutoAssignOpenJTalk = slices.Contains(selectedOpts, "auto_assign")
	cfg.AutoReadTextInVoice = slices.Contains(selectedOpts, "auto_read_tiv")
	cfg.ReadVCMembersOnly = slices.Contains(selectedOpts, "vc_members_only")
	cfg.AllowMemberDict = slices.Contains(selectedOpts, "allow_member_dict")

	if err := b.store.UpsertTTSGuildSettings(ctx, cfg); err != nil {
		b.logger.Error("failed to save guild settings from modal", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericSave)
		return
	}
	b.invalidateGuildSettings(guildStr)
	b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
	b.respondModalCardUpdate(e, b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), true, "✅ サーバー既定設定を更新しました。"))
}
