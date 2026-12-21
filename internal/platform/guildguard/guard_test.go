package guildguard

import (
	"errors"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

func TestRequireGuild(t *testing.T) {
	if err := RequireGuild(nil); !errors.Is(err, ErrDMNotAllowed) {
		t.Fatalf("expected ErrDMNotAllowed for nil guildID, got %v", err)
	}
	zero := snowflake.ID(0)
	if err := RequireGuild(&zero); !errors.Is(err, ErrDMNotAllowed) {
		t.Fatalf("expected ErrDMNotAllowed for zero guildID, got %v", err)
	}
	anyGuild := snowflake.ID(999999999999999999)
	if err := RequireGuild(&anyGuild); err != nil {
		t.Fatalf("expected nil for non-zero guildID, got %v", err)
	}
}

func TestEnforceGuildOnlyCommands(t *testing.T) {
	cmds := EnforceGuildOnlyCommands([]discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:             "status",
			Description:      "test",
			IntegrationTypes: []discord.ApplicationIntegrationType{discord.ApplicationIntegrationTypeUserInstall},
			Contexts:         []discord.InteractionContextType{discord.InteractionContextTypeBotDM},
		},
	})
	sc, ok := cmds[0].(discord.SlashCommandCreate)
	if !ok {
		t.Fatalf("expected SlashCommandCreate, got %T", cmds[0])
	}
	if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
		t.Fatalf("expected GuildInstall only, got %+v", sc.IntegrationTypes)
	}
	if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
		t.Fatalf("expected Guild context only, got %+v", sc.Contexts)
	}
}
