package tts

import (
	"context"
	"log/slog"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
	"github.com/liria24/bots/internal/platform/discordx"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/guildprofile"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

func botAvatarURL(client *bot.Client) string {
	return discordx.SelfAvatarURL(client)
}

func (b *Bot) newComponentRouter() *discordx.ComponentRouter {
	r := discordx.NewComponentRouter()

	// Join control panel actions
	r.HandleComponent(ttsui.CustomIDJoinSkip, b.handleJoinSkip)
	r.HandleComponent(ttsui.CustomIDJoinSkipAll, b.handleJoinSkipAll)
	r.HandleComponent(ttsui.CustomIDJoinLeave, b.handleJoinLeave)
	r.HandleComponent(ttsui.CustomIDJoinOpenVoice, b.handleJoinOpenVoice)
	r.HandleComponent(ttsui.CustomIDJoinOpenDict, b.handleJoinOpenDict)
	r.HandleComponent(ttsui.CustomIDJoinOpenSettings, b.handleJoinOpenSettings)
	r.HandleComponent(ttsui.CustomIDJoinOpenHelp, b.handleJoinOpenHelp)

	// Voice settings card (modal-opening route marked OpensModal: true)
	r.HandleComponentModal(ttsui.CustomIDVoiceEdit, b.handleVoiceEditOpen)
	r.HandleComponent(ttsui.CustomIDVoiceReroll, b.handleVoiceReroll)
	r.HandleComponent(ttsui.CustomIDVoiceToggleProvider, b.handleVoiceToggleProvider)
	r.HandleComponent(ttsui.CustomIDVoiceResetGuild, b.handleVoiceReset)
	r.HandleComponent(ttsui.CustomIDVoiceResetGlobal, b.handleVoiceReset)
	r.HandleComponent(ttsui.CustomIDVoiceResetAll, b.handleVoiceReset)
	r.HandleComponent(ttsui.CustomIDVoiceSelectProvider, b.handleVoiceSelectProvider)
	r.HandleComponent(ttsui.CustomIDVoiceSelect, b.handleVoiceSelectVoice)
	r.HandleComponent(ttsui.CustomIDVoiceSelectSpeaker, b.handleVoiceSelectVoice)

	// Guild settings card & profile (modal-opening routes marked OpensModal: true)
	r.HandleComponentModal(ttsui.CustomIDSettingsEdit, b.handleSettingsEditOpen)
	r.HandleComponent(ttsui.CustomIDSettingsOpenProfile, b.handleSettingsOpenProfile)
	r.HandleComponent(ttsui.CustomIDSettingsToggleProvider, b.handleSettingsToggleProvider)
	r.HandleComponent(ttsui.CustomIDSettingsSelectProvider, b.handleSettingsSelectProvider)
	r.HandleComponent(ttsui.CustomIDSettingsSelectVoice, b.handleSettingsSelectVoice)
	r.HandleComponent(ttsui.CustomIDSettingsSelectSpeaker, b.handleSettingsSelectVoice)
	r.HandleComponentModal(guildprofile.CustomIDEdit(ttsProfilePrefix), b.handleProfileComponent)
	r.HandleComponent(guildprofile.CustomIDAutoBio(ttsProfilePrefix), b.handleProfileComponent)
	r.HandleComponent(guildprofile.CustomIDReset(ttsProfilePrefix), b.handleProfileComponent)

	// Dictionary list card (modal-opening prefix routes marked OpensModal: true)
	r.HandleComponentPrefixModal(ttsui.CustomIDDictAddPrefix, b.handleDictAddOpen)
	r.HandleComponentPrefixModal(ttsui.CustomIDDictRemovePrefix, b.handleDictRemoveOpen)
	r.HandleComponentPrefix(ttsui.CustomIDDictPagePrefix, b.handleDictPage)
	r.HandleComponentPrefix(ttsui.CustomIDDictRefreshPrefix, b.handleDictRefresh)

	// Owner telemetry card
	r.HandleComponent(ttsui.CustomIDTelemetryWindowCurrent, b.handleTelemetryWindow)
	r.HandleComponent(ttsui.CustomIDTelemetryWindow24h, b.handleTelemetryWindow)
	r.HandleComponent(ttsui.CustomIDTelemetryWindow7d, b.handleTelemetryWindow)
	r.HandleComponentPrefix(ttsui.CustomIDTelemetryRefreshPrefix, b.handleTelemetryRefresh)

	// Modal submissions
	r.HandleModal(ttsui.CustomIDModalVoiceEdit, b.handleVoiceEditModalSubmit)
	r.HandleModal(ttsui.CustomIDModalSettingsEdit, b.handleSettingsEditModalSubmit)
	r.HandleModal(guildprofile.CustomIDModal(ttsProfilePrefix), b.handleProfileModalSubmit)
	r.HandleModalPrefix(ttsui.CustomIDModalDictAddPrefix, b.handleDictAddModalSubmit)
	r.HandleModalPrefix(ttsui.CustomIDModalDictRemovePrefix, b.handleDictRemoveModalSubmit)

	return r
}

func componentCustomID(e *events.ComponentInteractionCreate) (string, bool) {
	switch d := e.Data.(type) {
	case discord.ButtonInteractionData:
		return d.CustomID(), true
	case discord.MenuActionItemInteractionData:
		return d.CustomID(), true
	case discord.StringSelectMenuInteractionData:
		if len(d.Values) == 0 {
			return "", false
		}
		return d.CustomID(), true
	default:
		return "", false
	}
}

func (b *Bot) handleComponent(e *events.ComponentInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(errMsgGuildOnly).WithEphemeral(true))
		return
	}
	customID, ok := componentCustomID(e)
	if !ok {
		return
	}
	b.componentRouter.DispatchComponent(customID, e)
}

func (b *Bot) handleModalSubmit(e *events.ModalSubmitInteractionCreate) {
	if err := guildguard.RequireGuild(e.GuildID()); err != nil {
		_ = e.CreateMessage(discord.NewMessageCreate().WithContent(errMsgGuildOnly).WithEphemeral(true))
		return
	}
	b.componentRouter.DispatchModal(e.Data.CustomID, e)
}

func (b *Bot) handleJoinSkip(e *events.ComponentInteractionCreate) {
	guildID := *e.GuildID()
	if _, _, connected := b.pipeline.MonitoredChannels(guildID); connected && !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
		b.replyComponentEphemeral(e, errMsgVCControlRequired)
		return
	}
	if !b.pipeline.SkipCurrent(guildID) {
		b.replyComponentEphemeral(e, errMsgNotConnected)
		return
	}
	b.replyComponentEphemeral(e, "⏭️ 現在再生中の読み上げをスキップしました。")
}

func (b *Bot) handleJoinSkipAll(e *events.ComponentInteractionCreate) {
	guildID := *e.GuildID()
	if _, _, connected := b.pipeline.MonitoredChannels(guildID); connected && !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
		b.replyComponentEphemeral(e, errMsgVCControlRequired)
		return
	}
	if !b.pipeline.Skip(guildID) {
		b.replyComponentEphemeral(e, errMsgNotConnected)
		return
	}
	b.replyComponentEphemeral(e, "⏭️ 現在の読み上げと待機キューをすべてスキップしました。")
}

func (b *Bot) handleJoinLeave(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildID := *e.GuildID()
	guildStr := guildID.String()
	canManage := hasManageGuild(e.Member())
	_, _, connected := b.pipeline.MonitoredChannels(guildID)
	if connected {
		if !b.canControlActiveVC(guildID, e.User().ID, e.Member()) {
			b.replyComponentEphemeral(e, errMsgVCControlRequired)
			return
		}
	} else if !canManage {
		b.replyComponentEphemeral(e, errMsgNotConnected)
		return
	}
	_ = b.pipeline.Leave(ctx, guildID)
	if b.store != nil {
		_ = b.store.DeleteTTSActiveSession(ctx, guildStr)
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(ttsui.BuildDisconnectedPanelComponents(botAvatarURL(e.Client()))...))
}

func (b *Bot) handleJoinOpenVoice(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.logger.Error("failed to load user voice pref from panel", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(b.buildVoiceCardForRequest(req, guildCfg, source, e.User().EffectiveAvatarURL(), "")...).WithEphemeral(true))
}

func (b *Bot) handleJoinOpenDict(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	canManage := hasManageGuild(e.Member())
	guildCfg, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings for dict panel", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	entries, err := b.store.ListTTSDictEntries(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to list dict entries from panel", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericList)
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(ttsui.BuildDictListComponents(toDictEntryViews(entries), 0, canManage, guildCfg.AllowMemberDict, "")...).WithEphemeral(true))
}

func (b *Bot) handleJoinOpenSettings(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	canManage := hasManageGuild(e.Member())
	cfg, err := b.store.GetTTSGuildSettings(ctx, guildStr)
	if err != nil {
		b.logger.Error("failed to load guild settings from panel", slog.String("guild_id", guildStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(b.buildSettingsCardForConfig(cfg, botAvatarURL(e.Client()), canManage, "")...).WithEphemeral(true))
}

func (b *Bot) handleJoinOpenHelp(e *events.ComponentInteractionCreate) {
	_ = e.CreateMessage(ttsui.BuildHelpMessage(botAvatarURL(e.Client()), b.isOwner(e.User().ID)))
}

func (b *Bot) buildVoicevoxSpeakerSelectOptions(currentStyleID int) ([]discord.StringSelectMenuOption, string, int) {
	var curPtr *speech.Style
	if cur, ok := b.catalog.Lookup(currentStyleID); ok {
		curPtr = &cur
	}
	return ttsui.BuildVoicevoxSpeakerSelectOptions(b.catalog.Speakers(), curPtr)
}

func (b *Bot) buildVoicevoxStyleSelectOptions(speakerName string, currentStyleID int) []discord.StringSelectMenuOption {
	var styles []speech.Style
	if speakerName != "" {
		styles = b.catalog.StylesForSpeaker(speakerName)
	}
	var curPtr *speech.Style
	if cur, ok := b.catalog.Lookup(currentStyleID); ok {
		curPtr = &cur
	}
	return ttsui.BuildVoicevoxStyleSelectOptions(styles, curPtr, currentStyleID)
}

func (b *Bot) buildVoiceSelectOptions(provider, currentVoiceID string, currentStyleID int) []discord.StringSelectMenuOption {
	if provider == speech.ProviderVoicevox {
		_, speakerName, _ := b.buildVoicevoxSpeakerSelectOptions(currentStyleID)
		return b.buildVoicevoxStyleSelectOptions(speakerName, currentStyleID)
	}
	return ttsui.BuildVoiceSelectOptions(provider, currentVoiceID)
}

func (b *Bot) buildVoiceCardForRequest(req speech.SynthesisRequest, guildCfg store.TTSGuildSettings, source, userAvatar, notice string) []discord.LayoutComponent {
	label := b.formatVoiceLabel(req.Provider, req.VoiceID, req.StyleID)
	cfgView := toGuildSettingsView(guildCfg)
	if req.Provider == speech.ProviderVoicevox {
		speakerOpts, speakerName, totalSpeakers := b.buildVoicevoxSpeakerSelectOptions(req.StyleID)
		styleOpts := b.buildVoicevoxStyleSelectOptions(speakerName, req.StyleID)
		return ttsui.BuildVoiceCard(req, cfgView, source, label, userAvatar, notice, styleOpts, speakerOpts, totalSpeakers, b.emojis)
	}
	opts := b.buildVoiceSelectOptions(req.Provider, req.VoiceID, req.StyleID)
	return ttsui.BuildVoiceCard(req, cfgView, source, label, userAvatar, notice, opts, nil, 0, b.emojis)
}

func (b *Bot) buildSettingsCardForConfig(cfg store.TTSGuildSettings, avatarURL string, canManage bool, notice string) []discord.LayoutComponent {
	label := b.formatVoiceLabel(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	cfgView := toGuildSettingsView(cfg)
	if cfg.DefaultProvider == speech.ProviderVoicevox {
		speakerOpts, speakerName, totalSpeakers := b.buildVoicevoxSpeakerSelectOptions(cfg.StyleID)
		styleOpts := b.buildVoicevoxStyleSelectOptions(speakerName, cfg.StyleID)
		return ttsui.BuildSettingsCard(cfgView, label, avatarURL, canManage, notice, styleOpts, speakerOpts, totalSpeakers, b.emojis)
	}
	opts := b.buildVoiceSelectOptions(cfg.DefaultProvider, cfg.DefaultVoiceID, cfg.StyleID)
	return ttsui.BuildSettingsCard(cfgView, label, avatarURL, canManage, notice, opts, nil, 0, b.emojis)
}

func (b *Bot) respondModalCardUpdate(e *events.ModalSubmitInteractionCreate, components []discord.LayoutComponent) {
	if e.Message != nil {
		if err := e.UpdateMessage(discord.NewMessageUpdateV2(components...)); err == nil {
			return
		}
	}
	if err := e.CreateMessage(discord.NewMessageCreateV2(components...).WithEphemeral(true)); err != nil {
		b.logger.Debug("failed to respond to modal submit", slog.Any("err", err))
	}
}

func (b *Bot) replyComponentEphemeral(e *events.ComponentInteractionCreate, content string) {
	discordx.ReplyComponentEphemeral(e, b.logger, content)
}

func (b *Bot) replyModalEphemeral(e *events.ModalSubmitInteractionCreate, content string) {
	discordx.ReplyModalEphemeral(e, b.logger, content)
}
