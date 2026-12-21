package guildguard

import (
	"errors"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

// ErrDMNotAllowed is returned when an interaction has no GuildID (DM / Group DM).
var ErrDMNotAllowed = errors.New("guildguard: direct messages are disabled for guild-only commands")

// RequireGuild validates that an incoming interaction occurred inside a guild (not a DM / Group DM).
func RequireGuild(guildID *snowflake.ID) error {
	if guildID == nil || *guildID == 0 {
		return ErrDMNotAllowed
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
