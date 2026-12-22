package guildprofile

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/discordx"
)

const defaultManageDeniedMsg = "⛔ サーバー別プロフィールの変更には「サーバー管理」権限が必要です。"

// HandlerConfig configures shared /profile slash command, component, and modal handling.
type HandlerConfig struct {
	Prefix          string
	BotDisplayName  string
	AccentColor     int
	AutoBio         func() string
	HTTPClient      *http.Client
	Logger          *slog.Logger
	ManageDeniedMsg string
}

// Handler encapsulates the shared guild-profile card, button, overflow reset, and modal flows.
type Handler struct {
	cfg HandlerConfig
}

// NewHandler creates a Handler with safe defaults.
func NewHandler(cfg HandlerConfig) *Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.ManageDeniedMsg == "" {
		cfg.ManageDeniedMsg = defaultManageDeniedMsg
	}
	return &Handler{cfg: cfg}
}

func (h *Handler) autoBio() string {
	if h.cfg.AutoBio == nil {
		return ""
	}
	return h.cfg.AutoBio()
}

func (h *Handler) buildCard(avatarURL, notice string) []discord.LayoutComponent {
	return BuildCard(h.cfg.Prefix, h.cfg.BotDisplayName, avatarURL, h.autoBio(), h.cfg.AccentColor, notice)
}

// HandleSlashCommand renders the ephemeral V2 profile management card when permitted.
func (h *Handler) HandleSlashCommand(e *events.ApplicationCommandInteractionCreate, canManage bool) {
	if !canManage {
		discordx.ReplyEphemeral(e, h.cfg.Logger, defaultManageDeniedMsg)
		return
	}
	_ = e.CreateMessage(discord.NewMessageCreateV2(
		h.buildCard(discordx.SelfAvatarURL(e.Client()), "")...,
	).WithEphemeral(true))
}

// HandleComponent handles edit/auto-bio/reset profile interactions and reports whether customID matched.
// Caller must pass a validated guildID and permission check; deniedMsgOverride may be "" to use ManageDeniedMsg.
func (h *Handler) HandleComponent(
	e *events.ComponentInteractionCreate,
	guildID snowflake.ID,
	customID string,
	canManage bool,
) bool {
	isEdit := customID == CustomIDEdit(h.cfg.Prefix)
	isAutoBio := customID == CustomIDAutoBio(h.cfg.Prefix)
	isReset := customID == CustomIDReset(h.cfg.Prefix)
	if !isEdit && !isAutoBio && !isReset {
		return false
	}
	if !canManage {
		discordx.ReplyComponentEphemeral(e, h.cfg.Logger, h.cfg.ManageDeniedMsg)
		return true
	}
	if isEdit {
		// Modal-opening action: never call DeferUpdateMessage here.
		_ = e.Modal(BuildEditModal(h.cfg.Prefix))
		return true
	}
	if err := e.DeferUpdateMessage(); err != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		notice string
		err    error
		action string
	)
	if isAutoBio {
		action = "auto-bio"
		bio := h.autoBio()
		notice, err = ApplyUpdate(ctx, e.Client().Rest, guildID, UpdateInput{Bio: &bio})
	} else {
		action = "reset"
		notice, err = ApplyReset(ctx, e.Client().Rest, guildID)
	}
	if err != nil {
		notice = "⚠️ " + err.Error()
	}
	if _, uErr := e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(h.buildCard(discordx.SelfAvatarURL(e.Client()), notice)...),
	); uErr != nil {
		h.cfg.Logger.Warn("failed to update profile card", slog.String("prefix", h.cfg.Prefix), slog.String("action", action), slog.Any("err", uErr))
	}
	return true
}

// HandleModalSubmit handles the profile edit modal submit interaction and reports whether customID matched.
func (h *Handler) HandleModalSubmit(
	e *events.ModalSubmitInteractionCreate,
	guildID snowflake.ID,
	canManage bool,
) bool {
	if e.Data.CustomID != CustomIDModal(h.cfg.Prefix) {
		return false
	}
	if !canManage {
		discordx.ReplyModalEphemeral(e, h.cfg.Logger, h.cfg.ManageDeniedMsg)
		return true
	}
	if err := e.DeferCreateMessage(true); err != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	in, err := ParseUpdateFromModal(ctx, e.Data, h.cfg.HTTPClient)
	if err != nil {
		_, _ = e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(),
			e.Token(),
			discord.NewMessageUpdate().WithContent("⚠️ "+err.Error()),
		)
		return true
	}
	notice, err := ApplyUpdate(ctx, e.Client().Rest, guildID, in)
	if err != nil {
		notice = "⚠️ " + err.Error()
	}
	_, _ = e.Client().Rest.UpdateInteractionResponse(
		e.ApplicationID(),
		e.Token(),
		discord.NewMessageUpdateV2(h.buildCard(discordx.SelfAvatarURL(e.Client()), notice)...),
	)
	return true
}
