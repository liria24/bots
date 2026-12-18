package vrcitemsbot

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestVRCItemsCommandsGuildContextAndFormatting(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 7 {
		t.Fatalf("expected 7 commands (setup, status, check, unregister, mode, blocklist, help), got %d", len(cmds))
	}
	expectedNames := map[string]bool{
		"setup":      false,
		"status":     false,
		"check":      false,
		"unregister": false,
		"mode":       false,
		"blocklist":  false,
		"help":       false,
	}
	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if _, known := expectedNames[sc.Name]; !known {
			t.Fatalf("unexpected top-level command %q", sc.Name)
		}
		expectedNames[sc.Name] = true
		if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
			t.Fatalf("%s must be GuildInstall only", sc.Name)
		}
		if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
			t.Fatalf("%s must be Guild context only", sc.Name)
		}
	}
	for name, seen := range expectedNames {
		if !seen {
			t.Fatalf("missing expected command %q", name)
		}
	}
	if got := formatComma(1234567); got != "1,234,567" {
		t.Fatalf("expected 1,234,567, got %q", got)
	}
	if got := formatComma(999); got != "999" {
		t.Fatalf("expected 999, got %q", got)
	}
}
