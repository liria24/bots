package vrcitemsbot

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestVRCItemsCommandsGuildContextAndFormatting(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands (/vrc-items, /help), got %d", len(cmds))
	}
	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
			t.Fatalf("%s must be GuildInstall only", sc.Name)
		}
		if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
			t.Fatalf("%s must be Guild context only", sc.Name)
		}
	}
	if got := formatComma(1234567); got != "1,234,567" {
		t.Fatalf("expected 1,234,567, got %q", got)
	}
	if got := formatComma(999); got != "999" {
		t.Fatalf("expected 999, got %q", got)
	}
}
