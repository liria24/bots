package tts

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
)

func (b *Bot) handleTelemetryWindow(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	win := ttsui.TelemetryWindowCurrent
	if customID == ttsui.CustomIDTelemetryWindow24h {
		win = ttsui.TelemetryWindow24h
	} else if customID == ttsui.CustomIDTelemetryWindow7d {
		win = ttsui.TelemetryWindow7d
	}
	b.updateTelemetryCard(ctx, e, win)
}

func (b *Bot) handleTelemetryRefresh(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	win := ttsui.NormalizeTelemetryWindow(strings.TrimPrefix(customID, ttsui.CustomIDTelemetryRefreshPrefix))
	b.updateTelemetryCard(ctx, e, win)
}

func (b *Bot) updateTelemetryCard(ctx context.Context, e *events.ComponentInteractionCreate, window string) {
	if !b.isOwner(e.User().ID) {
		b.replyComponentEphemeral(e, errMsgOwnerOnly)
		return
	}
	if b.cfg.OwnerGuildID != 0 && *e.GuildID() != b.cfg.OwnerGuildID {
		b.replyComponentEphemeral(e, errMsgOwnerGuildOnly)
		return
	}
	if err := e.DeferUpdateMessage(); err != nil {
		return
	}
	snap, err := b.SampleAndTelemetrySnapshot(ctx)
	if err != nil {
		b.logger.Error("failed to refresh telemetry snapshot", slog.Any("err", err))
		_, _ = e.Client().Rest.CreateFollowupMessage(e.ApplicationID(), e.Token(), discord.NewMessageCreate().WithContent(errMsgGenericTelemetry).WithEphemeral(true))
		return
	}
	if _, uErr := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(ttsui.BuildTelemetryCardComponents(snap, window, botAvatarURL(e.Client()))...),
	); uErr != nil {
		b.logger.Warn("failed to update telemetry card", slog.Any("err", uErr))
	}
}
