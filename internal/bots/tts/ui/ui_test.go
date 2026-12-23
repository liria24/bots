package ui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/liria24/bots/internal/speech"
)

func TestClampChoiceNameAndCapOptionsWithCurrent(t *testing.T) {
	long := strings.Repeat("あ", 150)
	clamped := ClampChoiceName(long)
	if n := utf8.RuneCountInString(clamped); n != 100 {
		t.Fatalf("expected 100 runes, got %d", n)
	}

	items := make([]int, 30)
	for i := range items {
		items[i] = i
	}
	capped := CapOptionsWithCurrent(items, 25, func(v int) bool { return v == 29 })
	if len(capped) != 25 || capped[0] != 29 {
		t.Fatalf("expected len=25 with current item 29 prepended, got len=%d first=%d", len(capped), capped[0])
	}
}

func TestCardsAndModalsRespectDiscordLimits(t *testing.T) {
	voiceOpts := BuildVoiceSelectOptions(speech.ProviderOpenJTalk, speech.DefaultOpenJTalkVoiceID)
	cfg := GuildSettingsView{
		DefaultProvider:     speech.ProviderOpenJTalk,
		DefaultVoiceID:      speech.DefaultOpenJTalkVoiceID,
		StyleID:             speech.DefaultStyleID,
		SpeedScale:          1.0,
		VolumePercent:       100,
		AutoReadTextInVoice: true,
		AllowMemberDict:     true,
	}
	req := speech.SynthesisRequest{
		Provider:      speech.ProviderOpenJTalk,
		VoiceID:       speech.DefaultOpenJTalkVoiceID,
		SpeedScale:    1.0,
		VolumePercent: 100,
	}
	dictEntries := make([]DictEntryView, 10)
	for i := range dictEntries {
		dictEntries[i] = DictEntryView{EntryID: int64(i + 1), Pattern: fmt.Sprintf("w%d", i), Replacement: "よみ", Priority: 100}
	}

	cards := [][]discord.LayoutComponent{
		BuildHelpComponents("https://example.com/a.png", true),
		BuildJoinPanelComponents(1, 2, cfg, "https://example.com/a.png"),
		BuildDisconnectedPanelComponents("https://example.com/a.png"),
		BuildVoiceCard(req, cfg, "guild_override", "メイ", "https://example.com/a.png", "", voiceOpts, nil, 0, nil),
		BuildSettingsCard(cfg, "メイ", "https://example.com/a.png", true, "", voiceOpts, nil, 0, nil),
		BuildDictListComponents(dictEntries, 0, true, true, ""),
		BuildTelemetryCardComponents(speech.TelemetryResponse{Timestamp: "2026-12-22T00:00:00Z"}, TelemetryWindowCurrent, "https://example.com/a.png"),
	}
	for i, comps := range cards {
		if len(comps) == 0 || len(comps) > 40 {
			t.Fatalf("card %d has invalid top-level component count %d", i, len(comps))
		}
	}

	modals := []discord.ModalCreate{
		BuildVoiceEditModal(req, "global", voiceOpts),
		BuildSettingsEditModal(cfg, voiceOpts),
		BuildDictAddModal(0, true),
		BuildDictAddModal(0, false),
		BuildDictRemoveModal(0),
	}
	for _, m := range modals {
		if utf8.RuneCountInString(m.Title) > 45 {
			t.Fatalf("modal %s title exceeds 45 runes: %q", m.CustomID, m.Title)
		}
		if len(m.Components) < 1 || len(m.Components) > 5 {
			t.Fatalf("modal %s must have 1..5 top-level labels, got %d", m.CustomID, len(m.Components))
		}
		for _, comp := range m.Components {
			lbl, ok := comp.(discord.LabelComponent)
			if !ok {
				t.Fatalf("modal %s component must be LabelComponent, got %T", m.CustomID, comp)
			}
			if utf8.RuneCountInString(lbl.Label) > 45 {
				t.Fatalf("modal %s label exceeds 45 runes: %q", m.CustomID, lbl.Label)
			}
			if utf8.RuneCountInString(lbl.Description) > 100 {
				t.Fatalf("modal %s label description exceeds 100 runes: %q", m.CustomID, lbl.Description)
			}
		}
	}

	// VOICEVOX is labeled as the default provider and telemetry card shows 2-minute recent VVM window.
	provOpts := BuildProviderSelectOptions(speech.ProviderVoicevox, nil)
	var sawVVDefault, sawOJTDefault bool
	for _, opt := range provOpts {
		if opt.Value == speech.ProviderVoicevox && strings.Contains(opt.Description, "既定") {
			sawVVDefault = true
		}
		if opt.Value == speech.ProviderOpenJTalk && strings.Contains(opt.Description, "既定") {
			sawOJTDefault = true
		}
	}
	if !sawVVDefault || sawOJTDefault {
		t.Fatalf("expected （既定） on VOICEVOX only, got %+v", provOpts)
	}

	telCard := BuildTelemetryCardComponents(speech.TelemetryResponse{Timestamp: "2026-12-23T00:00:00Z"}, TelemetryWindowCurrent, "")
	rawTel, err := json.Marshal(telCard)
	if err != nil {
		t.Fatalf("marshal telemetry card: %v", err)
	}
	if !strings.Contains(string(rawTel), "直近2分モデル") || strings.Contains(string(rawTel), "直近5分モデル") {
		t.Fatalf("expected telemetry card to show 直近2分モデル, got %s", string(rawTel))
	}
}
