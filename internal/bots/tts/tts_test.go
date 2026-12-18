package tts

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestTTSCommandsGuildLockedAndFourZundamonStyles(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 6 {
		t.Fatalf("expected 6 commands (/join, /leave, /skip, /voice, /speed, /help), got %d", len(cmds))
	}

	expectedNames := map[string]bool{
		"join":  false,
		"leave": false,
		"skip":  false,
		"voice": false,
		"speed": false,
		"help":  false,
	}
	var voiceCmd *discord.SlashCommandCreate

	for _, cmd := range cmds {
		sc, ok := cmd.(discord.SlashCommandCreate)
		if !ok {
			t.Fatalf("expected SlashCommandCreate, got %T", cmd)
		}
		if _, known := expectedNames[sc.Name]; !known {
			t.Fatalf("unexpected top-level command %q", sc.Name)
		}
		expectedNames[sc.Name] = true
		if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
			t.Fatalf("%s must force GuildInstall only", sc.Name)
		}
		if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
			t.Fatalf("%s must force Guild context only", sc.Name)
		}
		if sc.Name == "voice" {
			copied := sc
			voiceCmd = &copied
		}
	}

	for name, seen := range expectedNames {
		if !seen {
			t.Fatalf("missing expected command %q", name)
		}
	}
	if voiceCmd == nil {
		t.Fatal("voice command not found")
	}

	styleOpt := voiceCmd.Options[0].(discord.ApplicationCommandOptionInt)
	if len(styleOpt.Choices) != 4 {
		t.Fatalf("expected strictly 4 0.vvm Zundamon choices, got %d", len(styleOpt.Choices))
	}
	expected := map[int]bool{3: true, 1: true, 7: true, 5: true}
	for _, ch := range styleOpt.Choices {
		if !expected[ch.Value] {
			t.Fatalf("unexpected voice style choice %d", ch.Value)
		}
		delete(expected, ch.Value)
	}
	if len(expected) != 0 {
		t.Fatalf("missing expected voice choices: %+v", expected)
	}
}
