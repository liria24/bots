package guildguard

import (
	"context"
	"errors"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

type fakeLeaver struct {
	left []snowflake.ID
}

func (f *fakeLeaver) LeaveGuild(guildID snowflake.ID, _ ...rest.RequestOpt) error {
	f.left = append(f.left, guildID)
	return nil
}

func TestGuardFailClosedAndMembership(t *testing.T) {
	empty := New(nil, nil)
	if empty.IsAllowed(123) {
		t.Fatal("empty guard must fail closed")
	}

	g := New([]snowflake.ID{1001}, nil)
	if err := g.CheckInteraction(nil); !errors.Is(err, ErrDMNotAllowed) {
		t.Fatalf("expected ErrDMNotAllowed for nil guildID, got %v", err)
	}
	unauth := snowflake.ID(2002)
	if err := g.CheckInteraction(&unauth); !errors.Is(err, ErrGuildNotAllowed) {
		t.Fatalf("expected ErrGuildNotAllowed, got %v", err)
	}
	auth := snowflake.ID(1001)
	if err := g.CheckInteraction(&auth); err != nil {
		t.Fatalf("expected nil for allowed guild, got %v", err)
	}

	leaver := &fakeLeaver{}
	if g.EnforceGuildMembership(context.Background(), leaver, unauth) {
		t.Fatal("expected unauthorized guild to return false")
	}
	if len(leaver.left) != 1 || leaver.left[0] != unauth {
		t.Fatalf("expected LeaveGuild(%s), got %+v", unauth, leaver.left)
	}
	if !g.EnforceGuildMembership(context.Background(), leaver, auth) {
		t.Fatal("expected allowed guild to return true")
	}
	if len(leaver.left) != 1 {
		t.Fatal("did not expect LeaveGuild for allowed guild")
	}

	readyLeaver := &fakeLeaver{}
	g.EnforceUnavailableGuilds(context.Background(), readyLeaver, []discord.UnavailableGuild{
		{ID: 1001, Unavailable: true},
		{ID: 3003, Unavailable: true},
		{ID: 3003, Unavailable: true},
		{ID: 4004, Unavailable: false},
	})
	if len(readyLeaver.left) != 2 || readyLeaver.left[0] != 3003 || readyLeaver.left[1] != 4004 {
		t.Fatalf("expected READY unavailable guilds [3003, 4004] left, got %+v", readyLeaver.left)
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
