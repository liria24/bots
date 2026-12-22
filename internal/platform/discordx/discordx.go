package discordx

import (
	"log/slog"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/liria24/bots/internal/platform/authz"
)

// HasManageGuild reports whether member has Administrator or ManageGuild permission.
func HasManageGuild(member *discord.ResolvedMember) bool {
	if member == nil {
		return false
	}
	return authz.CanManageGuildRoute(member.Permissions)
}

// SelfAvatarURL safely returns the bot's effective avatar URL, or "" if unavailable.
func SelfAvatarURL(client *bot.Client) string {
	if client == nil {
		return ""
	}
	if self, ok := client.Caches.SelfUser(); ok {
		return self.EffectiveAvatarURL()
	}
	return ""
}

// ReplyEphemeral sends an ephemeral plain-text reply to a slash command interaction.
func ReplyEphemeral(e *events.ApplicationCommandInteractionCreate, logger *slog.Logger, content string) {
	if err := e.CreateMessage(discord.NewMessageCreate().WithContent(content).WithEphemeral(true)); err != nil && logger != nil {
		logger.Debug("failed to send ephemeral reply", slog.Any("err", err))
	}
}

// ReplyComponentEphemeral sends an ephemeral plain-text reply to a component interaction.
func ReplyComponentEphemeral(e *events.ComponentInteractionCreate, logger *slog.Logger, content string) {
	if err := e.CreateMessage(discord.NewMessageCreate().WithContent(content).WithEphemeral(true)); err != nil && logger != nil {
		logger.Debug("failed to send component ephemeral reply", slog.Any("err", err))
	}
}

// ReplyModalEphemeral sends an ephemeral plain-text reply to a modal submit interaction.
func ReplyModalEphemeral(e *events.ModalSubmitInteractionCreate, logger *slog.Logger, content string) {
	if err := e.CreateMessage(discord.NewMessageCreate().WithContent(content).WithEphemeral(true)); err != nil && logger != nil {
		logger.Debug("failed to send modal ephemeral reply", slog.Any("err", err))
	}
}

// EditDeferred updates a deferred slash command response with plain text, logging errors at level.
func EditDeferred(e *events.ApplicationCommandInteractionCreate, logger *slog.Logger, level slog.Level, content string) {
	if _, err := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdate().WithContent(content),
	); err != nil && logger != nil {
		logger.Log(nil, level, "failed to edit deferred response", slog.Any("err", err))
	}
}

// EditDeferredV2 updates a deferred slash command response with Components V2 layout components.
func EditDeferredV2(e *events.ApplicationCommandInteractionCreate, logger *slog.Logger, components []discord.LayoutComponent) {
	if _, err := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(components...),
	); err != nil && logger != nil {
		logger.Debug("failed to edit deferred v2 response", slog.Any("err", err))
	}
}
