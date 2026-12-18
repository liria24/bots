package tts

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestTTSCommandsGuildLockedAndFourZundamonStyles(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands (/tts, /help), got %d", len(cmds))
	}
	for _, cmd := range cmds {
		sc, ok := cmd.(discord.SlashCommandCreate)
		if !ok {
			t.Fatalf("expected SlashCommandCreate, got %T", cmd)
		}
		if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
			t.Fatalf("%s must force GuildInstall only", sc.Name)
		}
		if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
			t.Fatalf("%s must force Guild context only", sc.Name)
		}
	}

	ttsCmd := cmds[0].(discord.SlashCommandCreate)
	foundVoice := false
	for _, opt := range ttsCmd.Options {
		sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
		if !ok || sub.Name != "voice" {
			continue
		}
		foundVoice = true
		styleOpt := sub.Options[0].(discord.ApplicationCommandOptionInt)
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
	if !foundVoice {
		t.Fatal("voice subcommand not found")
	}
}
