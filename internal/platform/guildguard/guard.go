package guildguard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

var (
	// ErrDMNotAllowed is returned when an interaction has no GuildID (DM / Group DM).
	ErrDMNotAllowed = errors.New("guildguard: direct messages are disabled for this private bot")
	// ErrGuildNotAllowed is returned when an interaction comes from an unapproved guild.
	ErrGuildNotAllowed = errors.New("guildguard: guild is not in the allowlist")
)

// GuildLeaver is a minimal subset of rest.Users for leaving unauthorized guilds.
type GuildLeaver interface {
	LeaveGuild(guildID snowflake.ID, opts ...rest.RequestOpt) error
}

// Guard enforces fail-closed guild allowlist protection for private owner bots (liria and tts).
type Guard struct {
	allowed map[snowflake.ID]struct{}
	logger  *slog.Logger
}

// New creates a Guard from an explicit list of allowed guild IDs.
// An empty allowlist fails closed (rejects every guild).
func New(allowedGuildIDs []snowflake.ID, logger *slog.Logger) *Guard {
	if logger == nil {
		logger = slog.Default()
	}
	allowed := make(map[snowflake.ID]struct{}, len(allowedGuildIDs))
	for _, id := range allowedGuildIDs {
		if id != 0 {
			allowed[id] = struct{}{}
		}
	}
	return &Guard{
		allowed: allowed,
		logger:  logger,
	}
}

// IsAllowed returns true only if guildID is present in the explicit allowlist.
func (g *Guard) IsAllowed(guildID snowflake.ID) bool {
	if g == nil || guildID == 0 {
		return false
	}
	_, ok := g.allowed[guildID]
	return ok
}

// CheckInteraction validates that an incoming interaction occurred inside an allowlisted guild.
func (g *Guard) CheckInteraction(guildID *snowflake.ID) error {
	if guildID == nil || *guildID == 0 {
		return ErrDMNotAllowed
	}
	if !g.IsAllowed(*guildID) {
		return fmt.Errorf("%w: %s", ErrGuildNotAllowed, guildID.String())
	}
	return nil
}

// EnforceGuildOnlyCommands strips user-install and DM contexts from all registered
// application commands, forcing GuildInstall + InteractionContextTypeGuild only.
func EnforceGuildOnlyCommands(cmds []discord.ApplicationCommandCreate) []discord.ApplicationCommandCreate {
	out := make([]discord.ApplicationCommandCreate, len(cmds))
	guildInstall := []discord.ApplicationIntegrationType{discord.ApplicationIntegrationTypeGuildInstall}
	guildContext := []discord.InteractionContextType{discord.InteractionContextTypeGuild}

	for i, cmd := range cmds {
		switch c := cmd.(type) {
		case discord.SlashCommandCreate:
			c.IntegrationTypes = guildInstall
			c.Contexts = guildContext
			out[i] = c
		case *discord.SlashCommandCreate:
			cp := *c
			cp.IntegrationTypes = guildInstall
			cp.Contexts = guildContext
			out[i] = cp
		case discord.UserCommandCreate:
			c.IntegrationTypes = guildInstall
			c.Contexts = guildContext
			out[i] = c
		case discord.MessageCommandCreate:
			c.IntegrationTypes = guildInstall
			c.Contexts = guildContext
			out[i] = c
		default:
			out[i] = cmd
		}
	}
	return out
}

// EnforceGuildMembership immediately calls LeaveGuild if guildID is not allowlisted.
// Returns true if the guild is allowed, false if left or leave failed.
func (g *Guard) EnforceGuildMembership(ctx context.Context, leaver GuildLeaver, guildID snowflake.ID) bool {
	if g.IsAllowed(guildID) {
		return true
	}
	g.logger.Warn("unauthorized guild detected; leaving guild immediately",
		slog.String("guild_id", guildID.String()),
	)
	if leaver != nil {
		if err := leaver.LeaveGuild(guildID, rest.WithCtx(ctx)); err != nil && !isGuildAlreadyLeftErr(err) {
			g.logger.Error("failed to leave unauthorized guild",
				slog.String("guild_id", guildID.String()),
				slog.Any("err", err),
			)
		}
	}
	return false
}

// EnforceUnavailableGuilds leaves any guild in a READY UnavailableGuild slice that is not allowlisted.
func (g *Guard) EnforceUnavailableGuilds(ctx context.Context, leaver GuildLeaver, guilds []discord.UnavailableGuild) {
	seen := make(map[snowflake.ID]struct{}, len(guilds))
	for _, ug := range guilds {
		if ctx.Err() != nil {
			return
		}
		if ug.ID == 0 {
			continue
		}
		if _, dup := seen[ug.ID]; dup {
			continue
		}
		seen[ug.ID] = struct{}{}
		g.EnforceGuildMembership(ctx, leaver, ug.ID)
	}
}

func isGuildAlreadyLeftErr(err error) bool {
	var rErr *rest.Error
	if !errors.As(err, &rErr) {
		return false
	}
	if rErr.Response != nil && rErr.Response.StatusCode == http.StatusNotFound {
		return true
	}
	return rErr.Code == rest.JSONErrorCodeUnknownGuild
}
