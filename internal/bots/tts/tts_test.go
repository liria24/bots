package tts

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestTTSCommandsGuildLockedAndFourZundamonStyles(t *testing.T) {
	if defaultStatusMessage != "Let me in with /join" {
		t.Fatalf("unexpected default status message: %q", defaultStatusMessage)
	}

	cmds := buildSlashCommands()
	if len(cmds) != 7 {
		t.Fatalf("expected 7 commands (/join, /leave, /skip, /voice, /speed, /volume, /help), got %d", len(cmds))
	}

	expectedNames := map[string]bool{
		"join":   false,
		"leave":  false,
		"skip":   false,
		"voice":  false,
		"speed":  false,
		"volume": false,
		"help":   false,
	}
	var voiceCmd *discord.SlashCommandCreate
	var volumeCmd *discord.SlashCommandCreate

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
		if sc.Name == "volume" {
			copied := sc
			volumeCmd = &copied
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

	if volumeCmd == nil || len(volumeCmd.Options) != 1 {
		t.Fatalf("volume command missing option: %+v", volumeCmd)
	}
	volOpt, ok := volumeCmd.Options[0].(discord.ApplicationCommandOptionInt)
	if !ok || volOpt.Name != "percent" || !volOpt.Required {
		t.Fatalf("unexpected volume percent option: %+v", volumeCmd.Options[0])
	}
	if volOpt.MinValue == nil || *volOpt.MinValue != 10 || volOpt.MaxValue == nil || *volOpt.MaxValue != 200 {
		t.Fatalf("unexpected volume bounds: min=%v max=%v", volOpt.MinValue, volOpt.MaxValue)
	}
}
