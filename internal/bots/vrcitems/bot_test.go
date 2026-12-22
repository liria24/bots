package vrcitemsbot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/vrcitems"
)

type fakeChannelGetter struct {
	channels map[snowflake.ID]discord.Channel
}

func (f *fakeChannelGetter) GetChannel(channelID snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	ch, ok := f.channels[channelID]
	if !ok {
		return nil, fmt.Errorf("missing channel %s", channelID)
	}
	return ch, nil
}

func TestValidateGuildNotificationChannelCrossGuild(t *testing.T) {
	var foreignCh discord.GuildTextChannel
	_ = json.Unmarshal([]byte(`{"id":"200","guild_id":"999","type":0,"name":"other"}`), &foreignCh)
	var ownCh discord.GuildTextChannel
	_ = json.Unmarshal([]byte(`{"id":"100","guild_id":"111","type":0,"name":"own"}`), &ownCh)

	rc := &fakeChannelGetter{channels: map[snowflake.ID]discord.Channel{100: ownCh, 200: foreignCh}}
	ctx := context.Background()

	if err := validateGuildNotificationChannel(ctx, rc, 111, 200); err == nil {
		t.Fatal("expected cross-guild channel rejected")
	}
	if err := validateGuildNotificationChannel(ctx, rc, 111, 0); err == nil {
		t.Fatal("expected zero channel rejected")
	}
	if err := validateGuildNotificationChannel(ctx, rc, 111, 100); err != nil {
		t.Fatalf("expected same-guild text channel accepted, got %v", err)
	}
}

func TestVRCItemsCommandsGuildContextAndFormatting(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 8 {
		t.Fatalf("expected 8 commands (setup, status, check, unregister, mode, blocklist, profile, help), got %d", len(cmds))
	}
	expectedNames := map[string]bool{
		"setup":      false,
		"status":     false,
		"check":      false,
		"unregister": false,
		"mode":       false,
		"blocklist":  false,
		"profile":    false,
		"help":       false,
	}
	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if sc.Name == "vrc-items" || sc.Name == "vrcitems" {
			t.Fatalf("bot-name prefix top-level command /%s is forbidden", sc.Name)
		}
		if _, known := expectedNames[sc.Name]; !known {
			t.Fatalf("unexpected top-level command %q", sc.Name)
		}
		expectedNames[sc.Name] = true
		if sc.Name == "profile" {
			if !sc.DefaultMemberPermissions.OK || sc.DefaultMemberPermissions.Value == nil || *sc.DefaultMemberPermissions.Value != discord.PermissionManageGuild {
				t.Fatalf("/profile must require PermissionManageGuild")
			}
		}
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
	helpComps := buildHelpComponents("https://cdn.discordapp.com/embed/avatars/0.png")
	helpRaw, err := json.Marshal(helpComps)
	if err != nil {
		t.Fatalf("marshal help: %v", err)
	}
	if !strings.Contains(string(helpRaw), "/profile") || !strings.Contains(string(helpRaw), `"type":24`) {
		t.Fatalf("expected /help V2 card with /profile and Collapsible, got %s", string(helpRaw))
	}
	if got := formatComma(1234567); got != "1,234,567" {
		t.Fatalf("expected 1,234,567, got %q", got)
	}
	if got := formatComma(999); got != "999" {
		t.Fatalf("expected 999, got %q", got)
	}
}

type dummySource struct {
	id   string
	name string
}

func (d dummySource) ID() string          { return d.id }
func (d dummySource) DisplayName() string { return d.name }
func (d dummySource) BrandColor() int     { return 0xFFFFFF }
func (d dummySource) FetchPage(context.Context, int) (vrcitems.FetchPageResult, error) {
	return vrcitems.FetchPageResult{}, nil
}

func TestVRCItemsMultiSourceMapDrivenBot(t *testing.T) {
	b := NewBot(Config{
		Sources: []vrcitems.ItemSource{
			dummySource{id: "jinxxy", name: "Jinxxy"},
			dummySource{id: "booth", name: "BOOTH"},
		},
	}, nil, nil, nil, nil, nil)

	if b.defaultSourceID() != "jinxxy" {
		t.Fatalf("expected first registered source jinxxy, got %s", b.defaultSourceID())
	}
	ids := b.sourceIDs()
	if len(ids) != 2 || ids[0] != "jinxxy" || ids[1] != "booth" {
		t.Fatalf("unexpected sourceIDs: %+v", ids)
	}

	cmds := buildSlashCommandsForSources(b.sources)
	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if sc.Name == "check" {
			opt := sc.Options[0].(discord.ApplicationCommandOptionString)
			if len(opt.Choices) != 2 || opt.Choices[0].Value != "jinxxy" || opt.Choices[1].Value != "booth" {
				t.Fatalf("unexpected /check source choices: %+v", opt.Choices)
			}
		}
	}
}

func TestVRCItemsClampRunesAndJoinLinesWithinLimit(t *testing.T) {
	if got := clampRunes(strings.Repeat("あ", 250), 200); utf8.RuneCountInString(got) != 200 || !strings.HasSuffix(got, "…") {
		t.Fatalf("unexpected clampRunes result len=%d suffix=%q", utf8.RuneCountInString(got), got[len(got)-3:])
	}

	var lines []string
	for i := 0; i < 60; i++ {
		lines = append(lines, fmt.Sprintf("- [shop] `booth:%d` %s", i, strings.Repeat("r", 60)))
	}
	joined := joinLinesWithinLimit("**ブロックリスト**:\n", lines, 2000)
	if n := utf8.RuneCountInString(joined); n > 2000 {
		t.Fatalf("expected /blocklist list <= 2000 runes, got %d", n)
	}
	if !strings.Contains(joined, "-# 他 ") {
		t.Fatalf("expected truncation summary line, got %q", joined)
	}
}
