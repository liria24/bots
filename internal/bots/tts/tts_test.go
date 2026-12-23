package tts

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

type fakeVoiceConn struct {
	voice.Conn
}

func (f *fakeVoiceConn) Open(_ context.Context, _ snowflake.ID, _, _ bool) error { return nil }
func (f *fakeVoiceConn) Close(_ context.Context)                                 {}
func (f *fakeVoiceConn) SetOpusFrameProvider(_ voice.OpusFrameProvider)          {}
func (f *fakeVoiceConn) Gateway() voice.Gateway                                  { return nil }
func (f *fakeVoiceConn) UDP() voice.UDPConn                                      { return nil }

type fakeVoiceMgr struct{}

func (fakeVoiceMgr) CreateConn(_ snowflake.ID) voice.Conn { return &fakeVoiceConn{} }
func (fakeVoiceMgr) GetConn(_ snowflake.ID) voice.Conn    { return &fakeVoiceConn{} }
func (fakeVoiceMgr) Close(_ context.Context)              {}

func TestTTSCommandsStructureAndLicenseAttribution(t *testing.T) {
	if defaultStatusMessage != "Let me in with /join" {
		t.Fatalf("unexpected default status message: %q", defaultStatusMessage)
	}

	cmds := buildSlashCommands(false)
	if len(cmds) != 8 {
		t.Fatalf("expected 8 global top-level commands (owner guild mode), got %d", len(cmds))
	}

	expectedNames := map[string]bool{
		"join": false, "leave": false, "skip": false,
		"voice": false, "dict": false, "settings": false, "profile": false, "help": false,
	}
	subCmds := make(map[string]map[string]bool)
	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if sc.Name == "tts" || sc.Name == "speed" || sc.Name == "volume" {
			t.Fatalf("forbidden/removed top-level command /%s must not exist", sc.Name)
		}
		if _, ok := expectedNames[sc.Name]; !ok {
			t.Fatalf("unexpected top-level command %q", sc.Name)
		}
		expectedNames[sc.Name] = true
		if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
			t.Fatalf("%s must force GuildInstall only", sc.Name)
		}
		if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
			t.Fatalf("%s must force Guild context only", sc.Name)
		}
		if sc.Name == "settings" {
			if !sc.DefaultMemberPermissions.OK || sc.DefaultMemberPermissions.Value == nil || *sc.DefaultMemberPermissions.Value != discord.PermissionManageGuild {
				t.Fatalf("/settings must set DefaultMemberPermissions=PermissionManageGuild, got %+v", sc.DefaultMemberPermissions)
			}
		}
		if sc.Name == "voice" {
			for _, opt := range sc.Options {
				if _, isSub := opt.(discord.ApplicationCommandOptionSubCommand); isSub {
					t.Fatal("/voice must be flattened without subcommands")
				}
			}
		}
		if sc.Name == "skip" {
			var foundAll bool
			for _, opt := range sc.Options {
				if bOpt, ok := opt.(discord.ApplicationCommandOptionBool); ok && bOpt.Name == "all" {
					foundAll = true
				}
			}
			if !foundAll {
				t.Fatal("/skip must expose optional bool option 'all'")
			}
		}
		for _, opt := range sc.Options {
			if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok {
				if subCmds[sc.Name] == nil {
					subCmds[sc.Name] = make(map[string]bool)
				}
				subCmds[sc.Name][sub.Name] = true
			}
		}
	}
	for name, seen := range expectedNames {
		if !seen {
			t.Fatalf("missing expected command %q", name)
		}
	}
	for _, s := range []string{"add", "remove", "list"} {
		if !subCmds["dict"][s] {
			t.Fatalf("/dict missing subcommand %q", s)
		}
	}

	globalWithTel := buildSlashCommands(true)
	if len(globalWithTel) != 9 {
		t.Fatalf("expected 9 global commands when telemetry fallback is enabled, got %d", len(globalWithTel))
	}
	ownerCmds := buildOwnerSlashCommands()
	if len(ownerCmds) != 1 {
		t.Fatalf("expected 1 owner guild command, got %d", len(ownerCmds))
	}
	telSC := ownerCmds[0].(discord.SlashCommandCreate)
	if telSC.Name != "telemetry" {
		t.Fatalf("expected owner guild command /telemetry, got %q", telSC.Name)
	}
	if !telSC.DefaultMemberPermissions.OK || telSC.DefaultMemberPermissions.Value == nil || *telSC.DefaultMemberPermissions.Value != discord.PermissionManageGuild {
		t.Fatalf("/telemetry must set DefaultMemberPermissions=PermissionManageGuild, got %+v", telSC.DefaultMemberPermissions)
	}
	if len(telSC.IntegrationTypes) != 1 || telSC.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
		t.Fatalf("/telemetry must force GuildInstall only")
	}
	if len(telSC.Contexts) != 1 || telSC.Contexts[0] != discord.InteractionContextTypeGuild {
		t.Fatalf("/telemetry must force Guild context only")
	}

	msg := ttsui.BuildHelpMessage("https://cdn.discordapp.com/embed/avatars/0.png", false)
	if !msg.Flags.Has(discord.MessageFlagIsComponentsV2) {
		t.Fatal("help message must set MessageFlagIsComponentsV2")
	}
	if !msg.Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatal("help message must be ephemeral")
	}
	if msg.Content != "" || len(msg.Embeds) != 0 {
		t.Fatalf("V2 help message must not set content or embeds (content=%q embeds=%d)", msg.Content, len(msg.Embeds))
	}
	raw, err := json.Marshal(msg.Components)
	if err != nil {
		t.Fatalf("marshal help components: %v", err)
	}
	text := string(raw)
	for _, must := range []string{
		`"type":24`, `"type":11`, `"size":4`,
		"CC BY 3.0", "Modified BSD", "MMDAgent Project Team",
		"Nagoya Institute of Technology", "Nara Institute of Science and Technology",
		"/skip [all]", "/voice [voice] [speed]",
	} {
		if !strings.Contains(text, must) {
			t.Fatalf("help components missing %q", must)
		}
	}
	for _, forbidden := range []string{"/usr/share/licenses/", "$0", "voicevox-go", "ManageGuild", "RE2", "/telemetry", "/speed", "/volume"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("non-owner help components must not expose %q", forbidden)
		}
	}
	count, overflowMax := inspectComponents(t, msg.Components)
	if count > 40 {
		t.Fatalf("help components exceed 40 limit: %d", count)
	}
	if overflowMax > 8 {
		t.Fatalf("help overflow menu items exceed 8 limit: %d", overflowMax)
	}

	ownerHelpMsg := ttsui.BuildHelpMessage("https://cdn.discordapp.com/embed/avatars/0.png", true)
	ownerRaw, err := json.Marshal(ownerHelpMsg.Components)
	if err != nil {
		t.Fatalf("marshal owner help components: %v", err)
	}
	if !strings.Contains(string(ownerRaw), "/telemetry") {
		t.Fatal("owner help components must include /telemetry")
	}
	if oc, om := inspectComponents(t, ownerHelpMsg.Components); oc > 40 || om > 8 {
		t.Fatalf("owner help exceeds limits: count=%d overflow=%d", oc, om)
	}
}

func inspectComponents(t *testing.T, comps any) (total int, maxOverflowItems int) {
	t.Helper()
	raw, err := json.Marshal(comps)
	if err != nil {
		t.Fatalf("marshal components: %v", err)
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal components: %v", err)
	}
	var walk func(node any)
	walk = func(node any) {
		switch v := node.(type) {
		case []any:
			for _, elem := range v {
				walk(elem)
			}
		case map[string]any:
			typeVal, hasType := v["type"].(float64)
			if hasType {
				total++
				cType := int(typeVal)
				if cType == int(discord.ComponentTypeSection) {
					if v["accessory"] == nil {
						t.Fatalf("Section component must have non-nil accessory: %+v", v)
					}
				}
				if cType == int(discord.ComponentTypeOverflowMenu) {
					items := 0
					if groups, ok := v["groups"].([]any); ok {
						for _, g := range groups {
							if gm, ok := g.(map[string]any); ok {
								if gComps, ok := gm["components"].([]any); ok {
									items += len(gComps)
								}
							}
						}
					}
					if items > maxOverflowItems {
						maxOverflowItems = items
					}
				}
			}
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(root)
	return total, maxOverflowItems
}

func TestComponentsV2CardsAndModalsConstraints(t *testing.T) {
	cfg := store.TTSGuildSettings{
		GuildID:             "100",
		DefaultProvider:     speech.ProviderOpenJTalk,
		DefaultVoiceID:      speech.DefaultOpenJTalkVoiceID,
		StyleID:             speech.DefaultStyleID,
		SpeedScale:          1.0,
		VolumePercent:       100,
		MaxChars:            90,
		AutoAssignOpenJTalk: true,
		AutoReadTextInVoice: true,
	}
	avatar := "https://cdn.discordapp.com/embed/avatars/0.png"
	req := speech.SynthesisRequest{
		Provider:   speech.ProviderOpenJTalk,
		VoiceID:    speech.DefaultOpenJTalkVoiceID,
		SpeedScale: 1.0,
	}
	voiceOpts := []discord.StringSelectMenuOption{
		discord.NewStringSelectMenuOption("メイ（ノーマル）", "mei_normal").WithDefault(true),
	}

	var manyEntries []store.TTSDictEntry
	for i := 1; i <= 25; i++ {
		manyEntries = append(manyEntries, store.TTSDictEntry{
			EntryID:     int64(i),
			Pattern:     fmt.Sprintf("word%d", i),
			Replacement: fmt.Sprintf("よみ%d", i),
			Priority:    100,
		})
	}

	cases := []struct {
		name      string
		comps     []discord.LayoutComponent
		wantTypes []string
		noSection bool
	}{
		{
			name:      "join panel with avatar",
			comps:     ttsui.BuildJoinPanelComponents(200, 300, toGuildSettingsView(cfg), avatar),
			wantTypes: []string{`"type":25`, `"type":26`, `"type":11`, `"size":4`, ttsui.CustomIDJoinOpenVoice, ttsui.CustomIDJoinSkipAll},
		},
		{
			name:      "join panel without avatar omits Section",
			comps:     ttsui.BuildJoinPanelComponents(200, 300, toGuildSettingsView(cfg), ""),
			wantTypes: []string{`"type":25`, `"type":26`, ttsui.CustomIDJoinOpenVoice},
			noSection: true,
		},
		{
			name:      "voice card with avatar",
			comps:     ttsui.BuildVoiceCard(req, toGuildSettingsView(cfg), "guild_override", "メイ（ノーマル）", avatar, "", voiceOpts, nil, 0, nil),
			wantTypes: []string{`"type":24`, `"type":25`, `"type":26`, `"type":11`},
		},
		{
			name:      "voice card without avatar omits Section",
			comps:     ttsui.BuildVoiceCard(req, toGuildSettingsView(cfg), "global_pref", "メイ（ノーマル）", "", "", voiceOpts, nil, 0, nil),
			wantTypes: []string{`"type":24`, `"type":25`, `"type":26`},
			noSection: true,
		},
		{
			name: "voice card voicevox 2-step >25 speakers",
			comps: ttsui.BuildVoiceCard(
				speech.SynthesisRequest{Provider: speech.ProviderVoicevox, StyleID: 3, SpeedScale: 1.0, PitchScale: 0.075},
				toGuildSettingsView(cfg), "global_pref", "ずんだもん（ノーマル） (ID: 3)", avatar, "",
				[]discord.StringSelectMenuOption{discord.NewStringSelectMenuOption("ノーマル", "3").WithDefault(true)},
				[]discord.StringSelectMenuOption{discord.NewStringSelectMenuOption("ずんだもん", "3").WithDefault(true)},
				30,
				nil,
			),
			wantTypes: []string{ttsui.CustomIDVoiceSelectSpeaker, ttsui.CustomIDVoiceSelect, "/voice voice:"},
		},
		{
			name:      "dict list empty admin",
			comps:     ttsui.BuildDictListComponents(nil, 0, true, true, ""),
			wantTypes: []string{`"type":24`, `"type":25`, `"type":26`, ttsui.CustomIDDictAddPrefix},
		},
		{
			name:      "dict list member allowed",
			comps:     ttsui.BuildDictListComponents(toDictEntryViews(manyEntries[:5]), 0, false, true, ""),
			wantTypes: []string{`"type":24`, `"type":25`, `"type":26`, ttsui.CustomIDDictAddPrefix},
		},
		{
			name:      "dict list member readonly",
			comps:     ttsui.BuildDictListComponents(toDictEntryViews(manyEntries[:5]), 0, false, false, ""),
			wantTypes: []string{`"type":24`},
		},
		{
			name:      "dict list 25 entries page 1",
			comps:     ttsui.BuildDictListComponents(toDictEntryViews(manyEntries), 1, true, true, ""),
			wantTypes: []string{`"type":24`, `"type":25`, `"type":26`},
		},
		{
			name:      "settings card admin",
			comps:     ttsui.BuildSettingsCard(toGuildSettingsView(cfg), "メイ（ノーマル）", avatar, true, "", voiceOpts, nil, 0, nil),
			wantTypes: []string{`"type":11`, `"size":4`},
		},
		{
			name:      "settings card readonly no avatar",
			comps:     ttsui.BuildSettingsCard(toGuildSettingsView(cfg), "メイ（ノーマル）", "", false, "", voiceOpts, nil, 0, nil),
			noSection: true,
		},
		{
			name:      "disconnected panel",
			comps:     ttsui.BuildDisconnectedPanelComponents(avatar),
			wantTypes: []string{`"type":11`},
		},
		{
			name: "telemetry card current with avatar",
			comps: ttsui.BuildTelemetryCardComponents(speech.TelemetryResponse{
				Timestamp: "2026-12-21T00:00:00Z",
				Runtime: speech.TelemetryRuntimeSnapshot{
					Residency:   speech.ResidencySnapshot{ActiveVCs: 1, Tier: "eco", RecentVVMs: 2, SingleEngineActive: true, Policy: speech.VoicevoxPoolPolicy{MaxSlots: 2, MaxRSSMB: 440}},
					ParentRSSMB: 85.2,
				},
			}, ttsui.TelemetryWindowCurrent, avatar),
			wantTypes: []string{`"type":24`, `"type":11`, ttsui.CustomIDTelemetryWindowCurrent, ttsui.CustomIDTelemetryRefreshPrefix + ttsui.TelemetryWindowCurrent},
		},
		{
			name:      "telemetry card 24h without avatar",
			comps:     ttsui.BuildTelemetryCardComponents(speech.TelemetryResponse{Timestamp: "2026-12-21T00:00:00Z"}, ttsui.TelemetryWindow24h, ""),
			wantTypes: []string{`"type":24`, ttsui.CustomIDTelemetryWindow24h},
			noSection: true,
		},
		{
			name:      "telemetry card 7d with avatar",
			comps:     ttsui.BuildTelemetryCardComponents(speech.TelemetryResponse{Timestamp: "2026-12-21T00:00:00Z"}, ttsui.TelemetryWindow7d, avatar),
			wantTypes: []string{`"type":24`, `"type":11`, ttsui.CustomIDTelemetryWindow7d},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			count, maxOverflow := inspectComponents(t, tc.comps)
			if count > 40 {
				t.Fatalf("component count %d exceeds Discord limit 40", count)
			}
			if maxOverflow > 8 {
				t.Fatalf("overflow menu items %d exceed Discord limit 8", maxOverflow)
			}
			raw, err := json.Marshal(tc.comps)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			s := string(raw)
			for _, wt := range tc.wantTypes {
				if !strings.Contains(s, wt) {
					t.Fatalf("expected JSON to contain %s, got %s", wt, s)
				}
			}
			if tc.noSection && strings.Contains(s, `"type":9`) {
				t.Fatalf("expected no Section component when avatar is empty, got %s", s)
			}
			for _, forbidden := range []string{"/usr/share/licenses/", "$0", "voicevox-go", "ManageGuild", "RE2", "%v"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("component JSON contains forbidden token %q: %s", forbidden, s)
				}
			}
		})
	}

	modals := []discord.ModalCreate{
		ttsui.BuildVoiceEditModal(req, "global", voiceOpts),
		ttsui.BuildVoiceEditModal(speech.SynthesisRequest{Provider: speech.ProviderVoicevox, StyleID: 3, SpeedScale: 1.0}, "guild", voiceOpts),
		ttsui.BuildSettingsEditModal(toGuildSettingsView(cfg), voiceOpts),
		ttsui.BuildDictAddModal(0, true),
		ttsui.BuildDictAddModal(0, false),
		ttsui.BuildDictRemoveModal(0),
	}
	for _, m := range modals {
		if utf8.RuneCountInString(m.Title) > 45 {
			t.Fatalf("modal %s title exceeds 45 runes: %q", m.CustomID, m.Title)
		}
		if len(m.Components) == 0 || len(m.Components) > 5 {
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
}

func TestMenuActionItemInteractionUnmarshal(t *testing.T) {
	payload := `{
		"id": "1234567890",
		"application_id": "999",
		"type": 3,
		"token": "tok",
		"version": 1,
		"guild_id": "100",
		"channel_id": "200",
		"message": {
			"id": "555",
			"channel_id": "200",
			"content": "",
			"timestamp": "2026-12-19T00:00:00.000Z",
			"author": {"id": "999", "username": "bot", "discriminator": "0000"}
		},
		"data": {
			"component_type": 26,
			"id": 7,
			"custom_id": "tts:join:open_voice"
		}
	}`
	inter, err := discord.UnmarshalInteraction([]byte(payload))
	if err != nil {
		t.Fatalf("UnmarshalInteraction failed for component_type 26: %v", err)
	}
	ci, ok := inter.(discord.ComponentInteraction)
	if !ok {
		t.Fatalf("expected discord.ComponentInteraction, got %T", inter)
	}
	mi, ok := ci.Data.(discord.MenuActionItemInteractionData)
	if !ok {
		t.Fatalf("expected MenuActionItemInteractionData, got %T", ci.Data)
	}
	if mi.CustomID() != "tts:join:open_voice" {
		t.Fatalf("unexpected custom_id: %q", mi.CustomID())
	}
}

func TestParseVoiceSelectionAndValidationAndAutocomplete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{}, st, nil, nil)

	// PR7-H2: Unsynced catalog allows numeric fallback; synced catalog rejects unknown IDs.
	if _, id, _, err := b.parseVoiceSelection(speech.ProviderVoicevox, "99999"); err != nil || id != 99999 {
		t.Fatalf("expected unsynced numeric fallback allowed, got id=%d err=%v", id, err)
	}
	if err := b.catalog.UpdateFromSpeakers(ctx, []speech.Style{{ID: 3, SpeakerName: "ずんだもん", StyleName: "ノーマル"}}); err != nil {
		t.Fatalf("UpdateFromSpeakers: %v", err)
	}
	if _, _, _, err := b.parseVoiceSelection(speech.ProviderVoicevox, "99999"); err == nil {
		t.Fatal("PR7-H2: expected unknown numeric style_id rejected when catalog is synced")
	}
	if _, id, _, err := b.parseVoiceSelection(speech.ProviderVoicevox, "3"); err != nil || id != 3 {
		t.Fatalf("expected known style_id 3 accepted, got id=%d err=%v", id, err)
	}

	// M-4: VOICEVOX rejects out-of-range pitch and any alpha rather than silently rounding/dropping.
	badPitch := 1.0
	alpha := 0.55
	if _, _, err := validateVoiceSetParams(speech.ProviderVoicevox, &badPitch, nil); err == nil {
		t.Fatal("M-4: expected VOICEVOX pitch > 0.15 rejected")
	}
	if _, _, err := validateVoiceSetParams(speech.ProviderVoicevox, nil, &alpha); err == nil {
		t.Fatal("M-4: expected VOICEVOX alpha rejected")
	}
	okPitch := 0.10
	if p, a, err := validateVoiceSetParams(speech.ProviderVoicevox, &okPitch, nil); err != nil || p != 0.10 || a != nil {
		t.Fatalf("expected valid VOICEVOX pitch accepted, got p=%v a=%v err=%v", p, a, err)
	}

	// L-1: Autocomplete uses user/guild effective provider when provider option is omitted.
	_ = st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: "g1", DefaultProvider: speech.ProviderVoicevox, StyleID: 3, SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90,
	})
	if got := b.resolveAutocompleteProvider(ctx, "g1", "u1", "settings", ""); got != speech.ProviderVoicevox {
		t.Fatalf("L-1: expected settings autocomplete provider voicevox, got %s", got)
	}
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: "", UserID: "u1", Provider: speech.ProviderOpenJTalk, VoiceID: "mei_happy", SpeedScale: 1.0,
	})
	if got := b.resolveAutocompleteProvider(ctx, "g1", "u1", "voice", ""); got != speech.ProviderOpenJTalk {
		t.Fatalf("L-1: expected user effective provider openjtalk for voice set autocomplete, got %s", got)
	}
}

func TestVoiceResolutionPriorityAndPrewarmRollbackAndDBErrorGuard(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	type prewarmCall struct {
		StyleIDs  []int `json:"style_ids"`
		Unclaimed bool  `json:"unclaimed"`
	}
	var (
		mu          sync.Mutex
		calls       []prewarmCall
		failPrewarm atomic.Bool
		verHits     atomic.Int32
	)
	failPrewarm.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			verHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			if failPrewarm.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"detail":"temp err"}`))
				return
			}
			var c prewarmCall
			_ = json.NewDecoder(r.Body).Decode(&c)
			mu.Lock()
			calls = append(calls, c)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/speakers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"name":"ずんだもん","speaker_uuid":"z","styles":[{"id":3,"name":"ノーマル","type":"streaming_talk"}]}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b := NewBot(Config{Voicevox: VoicevoxConfig{URL: srv.URL}}, st, nil, nil)
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))

	guildID := snowflake.ID(100)
	vcID := snowflake.ID(200)
	tcID := snowflake.ID(300)
	userOJT := snowflake.ID(1)
	userVV := snowflake.ID(2)

	_ = st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: guildID.String(), DefaultProvider: speech.ProviderOpenJTalk, DefaultVoiceID: "mei_normal",
		AutoAssignOpenJTalk: true, StyleID: 3, SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90, AutoReadTextInVoice: false,
	})
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: guildID.String(), UserID: userVV.String(), Provider: speech.ProviderVoicevox, StyleID: 14, SpeedScale: 1.2,
	})

	ready := make(chan error, 1)
	if err := b.pipeline.Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{userOJT: {}, userVV: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-ready

	// M-1: First /join prewarm fails (400) -> cooldown rolls back -> immediate retry succeeds with unclaimed=false (1 VC).
	b.runJoinPrewarm(guildID, 14)
	b.runJoinPrewarm(guildID, 14)
	mu.Lock()
	if len(calls) != 1 || calls[0].Unclaimed || calls[0].StyleIDs[0] != 14 {
		mu.Unlock()
		t.Fatalf("M-1: expected retry after failed prewarm rollback to succeed with unclaimed=false, got %+v", calls)
	}
	mu.Unlock()

	// M-2: Closing DB causes settings lookup error for uncached entries -> resolveUserSynthesisRequest returns err and /join prewarm skips.
	b.invalidateGuildSettings(guildID.String())
	b.invalidateUserPref("", userVV.String())
	_ = st.Close(ctx)
	fallbackReq, _, _, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), userVV.String())
	if err == nil {
		t.Fatal("M-2: expected error from resolveUserSynthesisRequest when store is closed")
	}
	if fallbackReq.Provider != speech.DefaultProvider || fallbackReq.StyleID != speech.DefaultStyleID {
		t.Fatalf("M-2: expected error fallback to preserve DefaultProvider and DefaultStyleID, got %+v", fallbackReq)
	}
	callsBefore := verHits.Load()
	b.handleJoinPrewarm(guildID, userVV)
	time.Sleep(50 * time.Millisecond)
	if verHits.Load() != callsBefore {
		t.Fatal("M-2: expected /join prewarm skipped on DB lookup error")
	}
}

func TestTTSSettingsCacheWarmAndInvalidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	guildID := snowflake.ID(600)
	userID := snowflake.ID(603)

	_ = st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: guildID.String(), DefaultProvider: speech.ProviderOpenJTalk, DefaultVoiceID: "mei_normal",
		SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90, AutoReadTextInVoice: true,
	})
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: guildID.String(), UserID: userID.String(), Provider: speech.ProviderVoicevox, StyleID: 21, SpeedScale: 1.1,
	})

	now := time.Unix(1750000000, 0).UTC()
	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote, URL: "http://127.0.0.1:1"}}, st, nil, nil)
	b.nowFn = func() time.Time { return now }
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	defer func() { _ = b.Shutdown(ctx) }()

	// Warm settings cache (including a negative lookup user).
	req, _, src, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), userID.String())
	if err != nil || src != "guild_override" || req.StyleID != 21 {
		t.Fatalf("warm lookup: req=%+v src=%s err=%v", req, src, err)
	}
	if _, _, src2, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), "9999"); err != nil || src2 != "guild_default" {
		t.Fatalf("warm negative lookup: src=%s err=%v", src2, err)
	}

	// Close DB reader: warm cache must still serve with 0 DB queries!
	_ = st.BotsReader().Close()
	reqWarm, _, srcWarm, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), userID.String())
	if err != nil || srcWarm != "guild_override" || reqWarm.StyleID != 21 {
		t.Fatalf("expected warm cache hit with closed reader, got req=%+v src=%s err=%v", reqWarm, srcWarm, err)
	}
	if _, _, srcNeg, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), "9999"); err != nil || srcNeg != "guild_default" {
		t.Fatalf("expected negative cache hit with closed reader, got src=%s err=%v", srcNeg, err)
	}

	// Global user invalidation clears cached entries for userID.
	b.invalidateUserPref("", userID.String())
	if _, _, _, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), userID.String()); err == nil {
		t.Fatal("expected DB error after global user invalidation with closed reader")
	}
	_ = st.Close(ctx)
}

type fakeInspector struct {
	stage map[snowflake.ID]bool
}

func (f fakeInspector) IsStageChannel(id snowflake.ID) bool { return f.stage[id] }
func (f fakeInspector) NonBotMemberCount(_, _ snowflake.ID) (int, bool) {
	return 1, true
}

func TestShutdownSavesSessionsAndAutoReconnectRules(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	now := time.Unix(1750000000, 0).UTC()
	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote, URL: "http://127.0.0.1:1"}}, st, nil, nil)
	b.nowFn = func() time.Time { return now }
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))

	ready := make(chan error, 1)
	if err := b.pipeline.Join(ctx, 100, 200, 300, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-ready

	// Shutdown must persist active session without deleting it.
	if err := b.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	saved, err := st.ListTTSActiveSessions(ctx)
	if err != nil || len(saved) != 1 || saved[0].GuildID != "100" || saved[0].VoiceChannelID != "200" {
		t.Fatalf("expected active session persisted across Shutdown, got %+v err=%v", saved, err)
	}

	// Fresh Bot simulates restart; auto-reconnect skips if VC is empty and consumes row atomically.
	b2 := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote, URL: "http://127.0.0.1:1"}}, st, nil, nil)
	b2.nowFn = func() time.Time { return now.Add(30 * time.Second) }
	b2.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))

	joined, err := b2.autoReconnectGuild(ctx, 100, fakeInspector{}, func(_ snowflake.ID) map[snowflake.ID]struct{} { return nil })
	if err != nil || joined {
		t.Fatalf("expected empty VC skipped, got joined=%v err=%v", joined, err)
	}
	if rem, _ := st.ListTTSActiveSessions(ctx); len(rem) != 0 {
		t.Fatalf("expected saved session atomically consumed, got %+v", rem)
	}

	// Stale (>120s) session is skipped.
	_ = st.SaveTTSActiveSessions(ctx, []store.TTSActiveSession{
		{GuildID: "100", VoiceChannelID: "200", TextChannelID: "300", SavedAt: now},
	})
	b2.nowFn = func() time.Time { return now.Add(121 * time.Second) }
	joined, err = b2.autoReconnectGuild(ctx, 100, fakeInspector{}, func(_ snowflake.ID) map[snowflake.ID]struct{} {
		return map[snowflake.ID]struct{}{42: {}}
	})
	if err != nil || joined {
		t.Fatalf("expected stale (>120s) session skipped, got joined=%v err=%v", joined, err)
	}

	// Fresh session with non-bot member reconnects once and does not overwrite manual /join.
	_ = st.SaveTTSActiveSessions(ctx, []store.TTSActiveSession{
		{GuildID: "100", VoiceChannelID: "200", TextChannelID: "300", SavedAt: now},
		{GuildID: "101", VoiceChannelID: "201", TextChannelID: "301", SavedAt: now},
	})
	b2.nowFn = func() time.Time { return now.Add(10 * time.Second) }
	ready101 := make(chan error, 1)
	_ = b2.pipeline.Join(ctx, 101, 999, 888, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready101 <- err })
	<-ready101

	if joined, err := b2.autoReconnectGuild(ctx, 101, fakeInspector{}, func(_ snowflake.ID) map[snowflake.ID]struct{} {
		return map[snowflake.ID]struct{}{42: {}}
	}); err != nil || joined {
		t.Fatalf("expected auto-reconnect not to overwrite manual /join, got joined=%v err=%v", joined, err)
	}
	if vc, tc, ok := b2.pipeline.MonitoredChannels(101); !ok || vc != 999 || tc != 888 {
		t.Fatalf("manual /join overwritten: vc=%d tc=%d ok=%v", vc, tc, ok)
	}

	joined, err = b2.autoReconnectGuild(ctx, 100, fakeInspector{}, func(_ snowflake.ID) map[snowflake.ID]struct{} {
		return map[snowflake.ID]struct{}{42: {}}
	})
	if err != nil || !joined {
		t.Fatalf("expected fresh session auto-reconnected, got joined=%v err=%v", joined, err)
	}
	// Explicit Leave deletes any saved session row.
	_ = st.SaveTTSActiveSessions(ctx, []store.TTSActiveSession{
		{GuildID: "100", VoiceChannelID: "200", TextChannelID: "300", SavedAt: now},
	})
	b2.pipeline.Leave(ctx, 100)
	if rem, _ := st.ListTTSActiveSessions(ctx); len(rem) != 0 {
		t.Fatalf("expected Leave to delete saved active session, got %+v", rem)
	}
	_ = b2.Shutdown(ctx)
}

func TestEmbeddedStartupCatalogSyncRunsOnlyWhenChanged(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{
		Voicevox: VoicevoxConfig{
			Mode:      speech.VoicevoxModeEmbedded,
			Bin:       os.Args[0],
			VVMTier:   "commercial",
			StopGrace: 100 * time.Millisecond,
		},
	}, st, nil, nil)

	fp, err := b.VoicevoxSupervisor().BinaryFingerprint()
	if err != nil {
		t.Fatalf("BinaryFingerprint: %v", err)
	}
	meta := store.TTSCatalogMeta{
		VVMTier:        "commercial",
		BinFingerprint: fp,
		SyncedAt:       time.Now().UTC(),
	}
	if err := b.Catalog().UpdateFromSpeakersWithMeta(ctx, []speech.Style{
		{ID: 3, SpeakerName: "ずんだもん", StyleName: "ノーマル", SpeakerUUID: "z"},
	}, meta); err != nil {
		t.Fatalf("seed catalog meta: %v", err)
	}

	// Matching (vvm_tier, bin_fingerprint) must skip spawning --dump-speakers entirely.
	if err := b.SyncEmbeddedCatalogOnStartup(ctx); err != nil {
		t.Fatalf("expected unchanged catalog metadata to skip --dump-speakers, got %v", err)
	}

	// Changing vvm_tier must trigger DumpSpeakers execution (which fails here because os.Args[0] is not voicevox-go).
	meta.VVMTier = "full"
	if err := st.UpsertTTSCatalogMeta(ctx, meta); err != nil {
		t.Fatalf("UpsertTTSCatalogMeta: %v", err)
	}
	if err := b.SyncEmbeddedCatalogOnStartup(ctx); err == nil {
		t.Fatal("expected SyncEmbeddedCatalogOnStartup to invoke --dump-speakers when vvm_tier changed")
	}
}

func TestDelayedPrewarmSkippedWhenDisconnectedAndRollsBackLease(t *testing.T) {
	if prewarmCallTimeout != 60*time.Second {
		t.Fatalf("expected prewarmCallTimeout=60s, got %s", prewarmCallTimeout)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	type prewarmReq struct {
		StyleIDs  []int `json:"style_ids"`
		Unclaimed bool  `json:"unclaimed"`
	}
	var (
		totalHits    atomic.Int32
		prewarmMu    sync.Mutex
		prewarmCalls []prewarmReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			var req prewarmReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			prewarmMu.Lock()
			prewarmCalls = append(prewarmCalls, req)
			prewarmMu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote, URL: srv.URL}}, st, nil, nil)
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	defer func() { _ = b.Shutdown(ctx) }()

	guildID := snowflake.ID(100)
	guildID2 := snowflake.ID(101)
	vcID := snowflake.ID(200)
	tcID := snowflake.ID(300)
	userVV := snowflake.ID(2)

	_ = st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: guildID.String(), DefaultProvider: speech.ProviderOpenJTalk, DefaultVoiceID: "mei_normal",
		StyleID: 3, SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90, AutoReadTextInVoice: false,
	})
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: guildID.String(), UserID: userVV.String(), Provider: speech.ProviderVoicevox, StyleID: 14, SpeedScale: 1.0,
	})

	// 1. Disconnected delayed /join prewarm must skip HTTP and leave cooldown unlocked.
	b.runJoinPrewarm(guildID, 14)
	b.handleJoinPrewarm(guildID, userVV)
	time.Sleep(50 * time.Millisecond)
	if got := totalHits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP hits when disconnected during join prewarm, got %d", got)
	}
	probeLease, ok := b.prewarm.TryAcquirePrewarm(14)
	if !ok {
		t.Fatal("expected prewarm cooldown unlocked after disconnected join prewarm")
	}
	b.prewarm.Rollback(probeLease)

	// 2. Single active VC: runJoinPrewarm sends unclaimed=false.
	ready := make(chan error, 1)
	if err := b.pipeline.Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{userVV: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-ready
	b.runJoinPrewarm(guildID, 14)

	// 3. Multi-VC (activeVCs > 1): runJoinPrewarm sends unclaimed=true so joining never evicts MinDwell slots.
	ready2 := make(chan error, 1)
	if err := b.pipeline.Join(ctx, guildID2, vcID+1, tcID+1, map[snowflake.ID]struct{}{userVV: {}}, func(err error) { ready2 <- err }); err != nil {
		t.Fatalf("Join guild 2: %v", err)
	}
	<-ready2
	b.runJoinPrewarm(guildID2, 22)

	prewarmMu.Lock()
	defer prewarmMu.Unlock()
	if len(prewarmCalls) != 2 {
		t.Fatalf("expected 2 /v1/prewarm calls, got %+v", prewarmCalls)
	}
	if prewarmCalls[0].Unclaimed || prewarmCalls[0].StyleIDs[0] != 14 {
		t.Fatalf("expected single-VC join prewarm unclaimed=false style=14, got %+v", prewarmCalls[0])
	}
	if !prewarmCalls[1].Unclaimed || prewarmCalls[1].StyleIDs[0] != 22 {
		t.Fatalf("expected multi-VC join prewarm unclaimed=true style=22, got %+v", prewarmCalls[1])
	}
}

func TestInFlightPrewarmCanceledOnGuildLeaveAndZeroVC(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var (
		mu       sync.Mutex
		started  = make(map[int]chan struct{})
		canceled = make(map[int]chan struct{})
	)
	for _, id := range []int{11, 22} {
		started[id] = make(chan struct{}, 1)
		canceled[id] = make(chan struct{})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			var req struct {
				StyleIDs []int `json:"style_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			id := req.StyleIDs[0]
			mu.Lock()
			sCh := started[id]
			cCh := canceled[id]
			mu.Unlock()
			select {
			case sCh <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			close(cCh)
		case "/v1/unload":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote, URL: srv.URL}}, st, nil, nil)
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	defer func() { _ = b.Shutdown(ctx) }()

	g1, g2 := snowflake.ID(101), snowflake.ID(102)
	r1 := make(chan error, 1)
	r2 := make(chan error, 1)
	_ = b.pipeline.Join(ctx, g1, 201, 301, map[snowflake.ID]struct{}{1: {}}, func(err error) { r1 <- err })
	_ = b.pipeline.Join(ctx, g2, 202, 302, map[snowflake.ID]struct{}{2: {}}, func(err error) { r2 <- err })
	<-r1
	<-r2

	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		b.runJoinPrewarm(g1, 11)
	}()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		b.runJoinPrewarm(g2, 22)
	}()

	select {
	case <-started[11]:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for guild 1 prewarm start")
	}
	select {
	case <-started[22]:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for guild 2 prewarm start")
	}

	// Leaving guild 1 cancels ONLY guild 1's prewarm and rolls back its prewarm lease.
	if !b.pipeline.Leave(ctx, g1) {
		t.Fatal("Leave(g1) returned false")
	}
	select {
	case <-canceled[11]:
	case <-time.After(time.Second):
		t.Fatal("expected guild 1 prewarm canceled on Leave(g1)")
	}
	select {
	case <-done1:
	case <-time.After(time.Second):
		t.Fatal("expected runJoinPrewarm(g1) to return after cancel")
	}
	select {
	case <-canceled[22]:
		t.Fatal("guild 2 prewarm must NOT be canceled when only guild 1 leaves")
	case <-time.After(50 * time.Millisecond):
	}
	if probe, ok := b.prewarm.TryAcquirePrewarm(11); !ok {
		t.Fatal("expected guild 1 prewarm lease rolled back after cancel")
	} else {
		b.prewarm.Rollback(probe)
	}

	// Leaving guild 2 (0-VC transition) cancels guild 2's prewarm promptly.
	if !b.pipeline.Leave(ctx, g2) {
		t.Fatal("Leave(g2) returned false")
	}
	select {
	case <-canceled[22]:
	case <-time.After(time.Second):
		t.Fatal("expected guild 2 prewarm canceled on 0-VC transition")
	}
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("expected runJoinPrewarm(g2) to return after cancel")
	}
}

func TestRunJoinPrewarmDeduplicatesConcurrentCalls(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			hits.Add(1)
			time.Sleep(40 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"results":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close(context.Background()) }()

	b := NewBot(Config{Voicevox: VoicevoxConfig{URL: srv.URL}}, st, nil, nil)
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	ready := make(chan error, 1)
	if err := b.pipeline.Join(context.Background(), 100, 200, 300, map[snowflake.ID]struct{}{1: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatal(err)
	}
	<-ready

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Go(func() {
			b.runJoinPrewarm(100, 77)
		})
	}
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected concurrent runJoinPrewarm deduplicated to 1 HTTP call, got %d", got)
	}
}

func TestCanControlActiveVCAndUserFacingError(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close(ctx) }()

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote}}, st, nil, nil)
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	defer func() { _ = b.Shutdown(ctx) }()

	guildID := snowflake.ID(500)
	vcID := snowflake.ID(501)
	tcID := snowflake.ID(502)
	inVCUser := snowflake.ID(10)
	outsideUser := snowflake.ID(20)

	ready := make(chan error, 1)
	if err := b.pipeline.Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{inVCUser: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-ready

	if !b.canControlActiveVC(guildID, inVCUser, nil) {
		t.Fatal("expected member inside active VC to be allowed")
	}
	if b.canControlActiveVC(guildID, outsideUser, nil) {
		t.Fatal("expected non-manager outside active VC to be denied")
	}
	mgr := &discord.ResolvedMember{Permissions: discord.PermissionManageGuild}
	if !b.canControlActiveVC(guildID, outsideUser, mgr) {
		t.Fatal("expected ManageGuild member outside active VC to be allowed")
	}
	for _, forbidden := range []string{"ManageGuild", "voicevox-go", "$0", "RE2", "%v"} {
		if strings.Contains(errMsgVCControlRequired, forbidden) {
			t.Fatalf("errMsgVCControlRequired contains forbidden token %q: %q", forbidden, errMsgVCControlRequired)
		}
	}
}

func TestChibiTTSValidationSelectionAndResolution(t *testing.T) {
	if !isValidProvider(speech.ProviderOpenJTalk) || !isValidProvider(speech.ProviderChibi) || !isValidProvider(speech.ProviderVoicevox) {
		t.Fatal("expected openjtalk, chibi, and voicevox to be valid providers")
	}
	if isValidProvider("unknown") {
		t.Fatal("expected unknown provider to be invalid")
	}

	if got := ttsui.NextProvider(speech.ProviderOpenJTalk); got != speech.ProviderChibi {
		t.Fatalf("NextProvider(openjtalk) = %q, want chibi", got)
	}
	if got := ttsui.NextProvider(speech.ProviderChibi); got != speech.ProviderVoicevox {
		t.Fatalf("NextProvider(chibi) = %q, want voicevox", got)
	}
	if got := ttsui.NextProvider(speech.ProviderVoicevox); got != speech.ProviderOpenJTalk {
		t.Fatalf("NextProvider(voicevox) = %q, want openjtalk", got)
	}

	// Pitch bounds [-6.0, +6.0] accepted; out-of-range and alpha rejected.
	for _, p := range []float64{-6.0, 0.0, 3.5, 6.0} {
		val := p
		gotPitch, gotAlpha, err := validateVoiceSetParams(speech.ProviderChibi, &val, nil)
		if err != nil || gotPitch != p || gotAlpha != nil {
			t.Fatalf("validateVoiceSetParams(chibi, %v) = (%v, %v, %v), want (%v, nil, nil)", p, gotPitch, gotAlpha, err, p)
		}
	}
	for _, bad := range []float64{-6.1, 6.1, 12.0} {
		val := bad
		if _, _, err := validateVoiceSetParams(speech.ProviderChibi, &val, nil); err == nil {
			t.Fatalf("expected Chibi pitch %v rejected", bad)
		}
	}
	alpha := 0.55
	if _, _, err := validateVoiceSetParams(speech.ProviderChibi, nil, &alpha); err == nil {
		t.Fatal("expected alpha rejected for Chibi-TTS")
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{Chibi: ChibiConfig{ModelsDir: t.TempDir()}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	voiceID, styleID, label, err := b.parseVoiceSelection(speech.ProviderChibi, "mio")
	if err != nil || voiceID != "mio" || styleID != speech.DefaultStyleID || !strings.Contains(label, "ミオ") {
		t.Fatalf("parseVoiceSelection(mio) = (%q, %d, %q, %v)", voiceID, styleID, label, err)
	}
	voiceID, styleID, label, err = b.parseVoiceSelection(speech.ProviderChibi, "yamato")
	if err != nil || voiceID != "yamato" || styleID != speech.DefaultStyleID || !strings.Contains(label, "ヤマト") {
		t.Fatalf("parseVoiceSelection(yamato) = (%q, %d, %q, %v)", voiceID, styleID, label, err)
	}
	for _, badVoice := range []string{"mei_normal", "3", "nonexistent"} {
		if _, _, _, err := b.parseVoiceSelection(speech.ProviderChibi, badVoice); err == nil {
			t.Fatalf("expected invalid Chibi voice %q rejected", badVoice)
		}
	}

	if got := b.formatVoiceLabel(speech.ProviderChibi, "yamato", 0); !strings.Contains(got, "ヤマト") {
		t.Fatalf("unexpected yamato label: %q", got)
	}
	if got := b.formatVoiceLabel(speech.ProviderChibi, "invalid_id", 0); !strings.Contains(got, "ミオ") {
		t.Fatalf("expected unknown Chibi voice to fall back to default mio label, got %q", got)
	}

	guildCfg := store.TTSGuildSettings{
		GuildID:             "g-chibi",
		DefaultProvider:     speech.ProviderChibi,
		DefaultVoiceID:      "mei_normal",
		StyleID:             speech.DefaultStyleID,
		SpeedScale:          1.1,
		VolumePercent:       100,
		MaxChars:            90,
		AutoAssignOpenJTalk: true,
	}
	if err := st.UpsertTTSGuildSettings(ctx, guildCfg); err != nil {
		t.Fatalf("UpsertTTSGuildSettings: %v", err)
	}
	if got := b.resolveAutocompleteProvider(ctx, "g-chibi", "u1", "settings", ""); got != speech.ProviderChibi {
		t.Fatalf("expected guild settings autocomplete provider chibi, got %s", got)
	}
	req, _, src, err := b.resolveUserSynthesisRequest(ctx, "g-chibi", "u1")
	if err != nil {
		t.Fatalf("resolveUserSynthesisRequest: %v", err)
	}
	if src != "guild_auto_pending" || req.Provider != speech.ProviderChibi || req.VoiceID != speech.DefaultChibiVoiceID || req.PitchScale != 0 {
		t.Fatalf("unexpected chibi guild default resolution: req=%+v src=%q", req, src)
	}

	if err := st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: "", UserID: "u-chibi", Provider: speech.ProviderChibi, VoiceID: "yamato", SpeedScale: 1.0,
	}); err != nil {
		t.Fatalf("UpsertTTSUserPref: %v", err)
	}
	if got := b.resolveAutocompleteProvider(ctx, "g-other", "u-chibi", "voice", ""); got != speech.ProviderChibi {
		t.Fatalf("expected user pref autocomplete provider chibi, got %s", got)
	}
}

func TestChibiTTSComponentsV2AndModals(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{Chibi: ChibiConfig{ModelsDir: t.TempDir()}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	voiceOpts := b.buildVoiceSelectOptions(speech.ProviderChibi, "yamato", 0)
	if len(voiceOpts) != 2 {
		t.Fatalf("expected 2 Chibi voice options, got %d", len(voiceOpts))
	}
	var sawYamatoDefault bool
	for _, opt := range voiceOpts {
		if opt.Value == "yamato" && opt.Default {
			sawYamatoDefault = true
		}
	}
	if !sawYamatoDefault {
		t.Fatalf("expected yamato option marked default, got %+v", voiceOpts)
	}

	helpMsg := ttsui.BuildHelpMessage("https://cdn.discordapp.com/embed/avatars/0.png", false)
	helpRaw, err := json.Marshal(helpMsg.Components)
	if err != nil {
		t.Fatalf("marshal help: %v", err)
	}
	helpText := string(helpRaw)
	for _, must := range []string{"Chibi-TTS", "Apache-2.0", "Simulacra Inc."} {
		if !strings.Contains(helpText, must) {
			t.Fatalf("help components missing %q", must)
		}
	}
	for _, forbidden := range []string{"/usr/share/licenses/", "$0", "voicevox-go", "ManageGuild", "RE2", "%v"} {
		if strings.Contains(helpText, forbidden) {
			t.Fatalf("help components contain forbidden text %q", forbidden)
		}
	}

	cfg := store.TTSGuildSettings{
		GuildID:         "100",
		DefaultProvider: speech.ProviderChibi,
		DefaultVoiceID:  "yamato",
		StyleID:         speech.DefaultStyleID,
		SpeedScale:      1.0,
		VolumePercent:   100,
		MaxChars:        90,
	}
	req := speech.SynthesisRequest{
		Provider:   speech.ProviderChibi,
		VoiceID:    "yamato",
		SpeedScale: 1.0,
		PitchScale: 1.5,
	}
	avatar := "https://cdn.discordapp.com/embed/avatars/0.png"

	cardCases := []struct {
		name  string
		comps []discord.LayoutComponent
		must  []string
	}{
		{
			name:  "voice card chibi",
			comps: ttsui.BuildVoiceCard(req, toGuildSettingsView(cfg), "global_pref", "ヤマト（男性・標準）", avatar, "", voiceOpts, nil, 0, nil),
			must:  []string{"Chibi-TTS", ttsui.CustomIDVoiceSelectProvider, ttsui.CustomIDVoiceSelect},
		},
		{
			name:  "settings card chibi admin",
			comps: ttsui.BuildSettingsCard(toGuildSettingsView(cfg), "ヤマト（男性・標準）", avatar, true, "", voiceOpts, nil, 0, nil),
			must:  []string{"Chibi-TTS", ttsui.CustomIDSettingsSelectProvider, ttsui.CustomIDSettingsSelectVoice},
		},
		{
			name:  "settings card chibi readonly",
			comps: ttsui.BuildSettingsCard(toGuildSettingsView(cfg), "ヤマト（男性・標準）", avatar, false, "", voiceOpts, nil, 0, nil),
			must:  []string{"Chibi-TTS"},
		},
	}
	for _, tc := range cardCases {
		t.Run(tc.name, func(t *testing.T) {
			count, maxOverflow := inspectComponents(t, tc.comps)
			if count > 40 {
				t.Fatalf("component count %d exceeds Discord limit 40", count)
			}
			if maxOverflow > 8 {
				t.Fatalf("overflow menu items %d exceed Discord limit 8", maxOverflow)
			}
			raw, err := json.Marshal(tc.comps)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			s := string(raw)
			for _, m := range tc.must {
				if !strings.Contains(s, m) {
					t.Fatalf("expected %s in %s", m, s)
				}
			}
			for _, forbidden := range []string{"/usr/share/licenses/", "$0", "voicevox-go", "ManageGuild", "RE2", "%v"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("component JSON contains forbidden text %q", forbidden)
				}
			}
		})
	}

	voiceModal := ttsui.BuildVoiceEditModal(req, "global", voiceOpts)
	voiceModalRaw, err := json.Marshal(voiceModal)
	if err != nil {
		t.Fatalf("marshal voice modal: %v", err)
	}
	if !strings.Contains(string(voiceModalRaw), "-5.0〜+5.0") {
		t.Fatalf("expected unified pitch hint in voice modal: %s", string(voiceModalRaw))
	}
	for _, must := range []string{speech.ProviderOpenJTalk, speech.ProviderChibi, speech.ProviderVoicevox, `"custom_id":"voice"`} {
		if !strings.Contains(string(voiceModalRaw), must) {
			t.Fatalf("voice modal missing %s: %s", must, string(voiceModalRaw))
		}
	}

	settingsModal := ttsui.BuildSettingsEditModal(toGuildSettingsView(cfg), voiceOpts)
	settingsModalRaw, err := json.Marshal(settingsModal)
	if err != nil {
		t.Fatalf("marshal settings modal: %v", err)
	}
	for _, must := range []string{speech.ProviderOpenJTalk, speech.ProviderChibi, speech.ProviderVoicevox} {
		if !strings.Contains(string(settingsModalRaw), must) {
			t.Fatalf("settings modal missing provider option %q: %s", must, string(settingsModalRaw))
		}
	}
	for _, m := range []discord.ModalCreate{voiceModal, settingsModal} {
		if utf8.RuneCountInString(m.Title) > 45 {
			t.Fatalf("modal %s title exceeds 45 runes: %q", m.CustomID, m.Title)
		}
		if len(m.Components) == 0 || len(m.Components) > 5 {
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
}

func TestChibiTTSPrewarmSkipsVoicevox(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var vvPrewarmHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version", "/v1/prewarm":
			vvPrewarmHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/unload":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b := NewBot(Config{
		Voicevox: VoicevoxConfig{
			Mode: speech.VoicevoxModeRemote,
			URL:  srv.URL,
		},
		Chibi: ChibiConfig{
			ModelsDir: t.TempDir(),
			StopGrace: 50 * time.Millisecond,
		},
	}, st, nil, nil)
	b.pipeline.SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	defer func() { _ = b.Shutdown(ctx) }()

	guildID := snowflake.ID(700)
	vcID := snowflake.ID(701)
	tcID := snowflake.ID(702)
	userChibi := snowflake.ID(703)

	if err := st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: guildID.String(), DefaultProvider: speech.ProviderOpenJTalk, DefaultVoiceID: speech.DefaultOpenJTalkVoiceID,
		StyleID: speech.DefaultStyleID, SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: guildID.String(), UserID: userChibi.String(), Provider: speech.ProviderChibi, VoiceID: "mio", SpeedScale: 1.0,
	}); err != nil {
		t.Fatal(err)
	}

	ready := make(chan error, 1)
	if err := b.pipeline.Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{userChibi: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-ready

	if b.Chibi().IsLoaded() {
		t.Fatal("expected ChibiProvider unloaded before first prewarm or synthesis")
	}

	b.handleJoinPrewarm(guildID, userChibi)
	time.Sleep(100 * time.Millisecond)

	if got := vvPrewarmHits.Load(); got != 0 {
		t.Fatalf("expected 0 voicevox-go prewarm/version hits for Chibi user, got %d", got)
	}
	if b.Chibi().IsLoaded() {
		t.Fatal("expected ChibiProvider to remain unloaded when model files are missing")
	}

	// Leaving last VC (0-VC transition) schedules Chibi unload without panicking.
	if !b.pipeline.Leave(ctx, guildID) {
		t.Fatal("expected Leave to return true")
	}
	time.Sleep(80 * time.Millisecond)
	if b.Chibi().IsLoaded() {
		t.Fatal("expected ChibiProvider unloaded after 0-VC transition")
	}
}

func TestBotFlagMemberCacheOnlyRetainsBotFlags(t *testing.T) {
	c := newBotFlagMemberCache()
	g1 := snowflake.ID(100)
	g2 := snowflake.ID(200)
	botID := snowflake.ID(1)
	humanID := snowflake.ID(2)

	c.AddMember(discord.Member{GuildID: g1, User: discord.User{ID: humanID, Username: "alice", Bot: false}})
	c.AddMember(discord.Member{GuildID: g1, User: discord.User{ID: botID, Username: "helper", Bot: true}})
	c.AddMember(discord.Member{GuildID: g2, User: discord.User{ID: botID, Username: "helper2", Bot: true}})

	if c.MemberCache() != nil {
		t.Fatal("expected nil underlying GroupedCache")
	}
	if got := c.MembersLen(g1); got != 1 {
		t.Fatalf("expected only 1 bot entry in g1, got %d", got)
	}
	if got := c.MembersAllLen(); got != 2 {
		t.Fatalf("expected 2 bot entries total, got %d", got)
	}
	if _, ok := c.Member(g1, humanID); ok {
		t.Fatal("human member must not be retained")
	}
	m, ok := c.Member(g1, botID)
	if !ok || !m.User.Bot || m.User.ID != botID || m.GuildID != g1 || m.User.Username != "" {
		t.Fatalf("unexpected bot member entry: ok=%v member=%+v", ok, m)
	}
	var iterated []snowflake.ID
	for bm := range c.Members(g1) {
		iterated = append(iterated, bm.User.ID)
	}
	if len(iterated) != 1 || iterated[0] != botID {
		t.Fatalf("unexpected Members iterator output: %+v", iterated)
	}

	// Updating bot to non-bot evicts entry and prunes empty guild map.
	c.AddMember(discord.Member{GuildID: g1, User: discord.User{ID: botID, Bot: false}})
	if _, ok := c.Member(g1, botID); ok || c.MembersLen(g1) != 0 {
		t.Fatalf("expected bot evicted on non-bot update, ok=%v len=%d", ok, c.MembersLen(g1))
	}

	if _, removed := c.RemoveMember(g2, botID); !removed || c.MembersAllLen() != 0 {
		t.Fatalf("expected RemoveMember to clean up g2, removed=%v total=%d", removed, c.MembersAllLen())
	}
	c.AddMember(discord.Member{GuildID: g2, User: discord.User{ID: botID, Bot: true}})
	c.RemoveMembersByGuildID(g2)
	if c.MembersAllLen() != 0 {
		t.Fatalf("expected RemoveMembersByGuildID to clear g2, total=%d", c.MembersAllLen())
	}
}

func TestSingleEngineModeMutualExclusion(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var unloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/unload":
			unloads.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// SingleEngineMode enabled: respects cooldown, then unloads idle voicevox when Chibi attempts cold load.
	b := NewBot(Config{
		Voicevox: VoicevoxConfig{
			Mode: speech.VoicevoxModeRemote,
			URL:  srv.URL,
		},
		Chibi: ChibiConfig{ModelsDir: t.TempDir()},
		Residency: ResidencyConfig{
			SingleEngineMode:     true,
			SingleEngineCooldown: 50 * time.Millisecond,
		},
	}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	if err := b.voicevox.Prewarm(ctx, []int{3}, false); err != nil {
		t.Fatalf("voicevox Prewarm: %v", err)
	}
	// Within cooldown -> must NOT unload voicevox (prevents thrashing).
	_ = b.Chibi().Prewarm(ctx)
	if got := unloads.Load(); got != 0 {
		t.Fatalf("expected 0 unloads within cooldown, got %d", got)
	}
	// Past cooldown -> Chibi cold load BeforeLoad hook unloads idle voicevox.
	time.Sleep(70 * time.Millisecond)
	_ = b.Chibi().Prewarm(ctx)
	if got := unloads.Load(); got != 1 {
		t.Fatalf("expected 1 unload after cooldown, got %d", got)
	}

	// SingleEngineMode disabled: never unloads voicevox when Chibi attempts cold load.
	unloads.Store(0)
	bOff := NewBot(Config{
		Voicevox: VoicevoxConfig{
			Mode: speech.VoicevoxModeRemote,
			URL:  srv.URL,
		},
		Chibi: ChibiConfig{ModelsDir: t.TempDir()},
		Residency: ResidencyConfig{
			SingleEngineMode:     false,
			SingleEngineCooldown: 10 * time.Millisecond,
		},
	}, st, nil, nil)
	defer func() { _ = bOff.Shutdown(ctx) }()

	if err := bOff.voicevox.Prewarm(ctx, []int{3}, false); err != nil {
		t.Fatalf("voicevox Prewarm (disabled): %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	_ = bOff.Chibi().Prewarm(ctx)
	if got := unloads.Load(); got != 0 {
		t.Fatalf("expected 0 unloads when SingleEngineMode is disabled, got %d", got)
	}
}

func TestTTSSettingsCacheKeyScopedInvalidationAndLRU(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	cache := newTTSSettingsCacheWithLimits(2, 2)

	// 1. Seed guilds A and B; invalidating A leaves B cached.
	defA, err := st.GetTTSGuildSettings(ctx, "guild-a")
	if err != nil {
		t.Fatal(err)
	}
	defA.MaxChars = 60
	if err := st.UpsertTTSGuildSettings(ctx, defA); err != nil {
		t.Fatal(err)
	}
	defB, err := st.GetTTSGuildSettings(ctx, "guild-b")
	if err != nil {
		t.Fatal(err)
	}
	defB.MaxChars = 70
	if err := st.UpsertTTSGuildSettings(ctx, defB); err != nil {
		t.Fatal(err)
	}

	gotA, err := cache.GetGuildSettings(ctx, st, "guild-a")
	if err != nil || gotA.MaxChars != 60 {
		t.Fatalf("guild-a got %+v err=%v", gotA, err)
	}
	gotB, err := cache.GetGuildSettings(ctx, st, "guild-b")
	if err != nil || gotB.MaxChars != 70 {
		t.Fatalf("guild-b got %+v err=%v", gotB, err)
	}

	// Update A and B in DB, invalidate ONLY A -> A refreshes, B stays cached at 70.
	defA.MaxChars = 80
	_ = st.UpsertTTSGuildSettings(ctx, defA)
	defB.MaxChars = 90
	_ = st.UpsertTTSGuildSettings(ctx, defB)
	cache.InvalidateGuild("guild-a")

	gotA2, _ := cache.GetGuildSettings(ctx, st, "guild-a")
	gotB2, _ := cache.GetGuildSettings(ctx, st, "guild-b")
	if gotA2.MaxChars != 80 {
		t.Fatalf("expected guild-a refreshed to 80, got %d", gotA2.MaxChars)
	}
	if gotB2.MaxChars != 70 {
		t.Fatalf("expected guild-b to remain cached at 70, got %d", gotB2.MaxChars)
	}

	// 2. LRU cap=2: accessing guild-a keeps guild-a, so inserting guild-c evicts guild-b (oldest).
	_, _ = cache.GetGuildSettings(ctx, st, "guild-a")
	_, _ = cache.GetGuildSettings(ctx, st, "guild-c")
	cache.mu.Lock()
	_, hasA := cache.guildMap["guild-a"]
	_, hasB := cache.guildMap["guild-b"]
	_, hasC := cache.guildMap["guild-c"]
	guildLen := cache.guildLRU.Len()
	guildInFlightLen := len(cache.guildInFlight)
	guildGenLen := len(cache.guildGen)
	cache.mu.Unlock()
	if guildLen != 2 || !hasA || hasB || !hasC {
		t.Fatalf("unexpected guild LRU state len=%d hasA=%v hasB=%v hasC=%v", guildLen, hasA, hasB, hasC)
	}
	if guildInFlightLen != 0 || guildGenLen != 0 {
		t.Fatalf("expected epoch maps cleaned up, inFlight=%d gen=%d", guildInFlightLen, guildGenLen)
	}

	// 3. Key-scoped and global user pref invalidation.
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{GuildID: "g1", UserID: "u1", Provider: speech.ProviderOpenJTalk, VoiceID: "mei_normal", SpeedScale: 1.0})
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{GuildID: "g2", UserID: "u2", Provider: speech.ProviderOpenJTalk, VoiceID: "takumi_normal", SpeedScale: 1.0})

	p1, err := cache.ResolveUserPref(ctx, st, "g1", "u1")
	if err != nil || p1 == nil || p1.VoiceID != "mei_normal" {
		t.Fatalf("u1 initial got %+v err=%v", p1, err)
	}
	p2, err := cache.ResolveUserPref(ctx, st, "g2", "u2")
	if err != nil || p2 == nil || p2.VoiceID != "takumi_normal" {
		t.Fatalf("u2 initial got %+v err=%v", p2, err)
	}

	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{GuildID: "g1", UserID: "u1", Provider: speech.ProviderOpenJTalk, VoiceID: "mei_happy", SpeedScale: 1.0})
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{GuildID: "g2", UserID: "u2", Provider: speech.ProviderOpenJTalk, VoiceID: "takumi_happy", SpeedScale: 1.0})
	cache.InvalidateUser("g1", "u1")

	p1After, _ := cache.ResolveUserPref(ctx, st, "g1", "u1")
	p2After, _ := cache.ResolveUserPref(ctx, st, "g2", "u2")
	if p1After == nil || p1After.VoiceID != "mei_happy" {
		t.Fatalf("expected u1 refreshed to mei_happy, got %+v", p1After)
	}
	if p2After == nil || p2After.VoiceID != "takumi_normal" {
		t.Fatalf("expected u2 to stay cached at takumi_normal, got %+v", p2After)
	}

	// Global invalidation for u2 refreshes u2 across all guilds.
	cache.InvalidateUser("", "u2")
	p2Global, _ := cache.ResolveUserPref(ctx, st, "g2", "u2")
	if p2Global == nil || p2Global.VoiceID != "takumi_happy" {
		t.Fatalf("expected u2 refreshed globally to takumi_happy, got %+v", p2Global)
	}

	// 4. Concurrent reads/invalidations leave epoch maps empty and stay race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			for j := 0; j < 20; j++ {
				if j%3 == 0 {
					cache.InvalidateGuild("guild-a")
					cache.InvalidateUser("g1", "u1")
				} else if j%5 == 0 {
					cache.InvalidateUser("", "u2")
				}
				_, _ = cache.GetGuildSettings(ctx, st, "guild-a")
				_, _ = cache.GetGuildSettings(ctx, st, "guild-b")
				_, _ = cache.ResolveUserPref(ctx, st, "g1", "u1")
				_, _ = cache.ResolveUserPref(ctx, st, "g2", "u2")
			}
		})
	}
	wg.Wait()

	cache.mu.Lock()
	leaks := len(cache.guildInFlight) + len(cache.guildGen) + len(cache.userKeyInFlight) + len(cache.userKeyGen) + len(cache.userGlobalInFlight) + len(cache.userGlobalGen)
	cache.mu.Unlock()
	if leaks != 0 {
		t.Fatalf("expected zero leaked epoch map entries, got %d", leaks)
	}
}

func TestDynamicSingleEngineModeAndSessionLeftHook(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var unloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/pool/policy":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/unload":
			unloads.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b := NewBot(Config{
		Voicevox: VoicevoxConfig{
			Mode: speech.VoicevoxModeRemote,
			URL:  srv.URL,
		},
		Chibi: ChibiConfig{ModelsDir: t.TempDir()},
		Residency: ResidencyConfig{
			SingleEngineMode:     true,
			SingleEngineCooldown: 10 * time.Millisecond,
		},
	}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	if err := b.voicevox.Prewarm(ctx, []int{3}, false); err != nil {
		t.Fatalf("voicevox Prewarm: %v", err)
	}
	time.Sleep(25 * time.Millisecond)

	// Simulate 2 active VCs -> mutual exclusion turns OFF.
	b.Residency().OnSessionsChanged(2)
	if b.Residency().ShouldEnforceSingleEngine() {
		t.Fatal("expected single-engine OFF at 2 VCs")
	}
	_ = b.Chibi().Prewarm(ctx)
	if got := unloads.Load(); got != 0 {
		t.Fatalf("expected 0 unloads with 2 active VCs, got %d", got)
	}

	// Join 2 guilds via Pipeline and leave 1 -> onSessionLeft notifies ResidencyController.
	b.Pipeline().SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	_ = b.Pipeline().Join(ctx, snowflake.ID(1), snowflake.ID(10), snowflake.ID(100), map[snowflake.ID]struct{}{snowflake.ID(42): {}}, nil)
	_ = b.Pipeline().Join(ctx, snowflake.ID(2), snowflake.ID(20), snowflake.ID(200), map[snowflake.ID]struct{}{snowflake.ID(43): {}}, nil)
	if b.Residency().ShouldEnforceSingleEngine() {
		t.Fatal("expected single-engine OFF after joining 2 guilds")
	}
	b.Pipeline().Leave(ctx, snowflake.ID(2))
	if !b.Residency().ShouldEnforceSingleEngine() {
		t.Fatal("expected single-engine re-enabled after dropping back to 1 guild via Leave")
	}
}

func TestCrossEngineVoiceSearchAndPatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{Chibi: ChibiConfig{ModelsDir: t.TempDir()}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	// Empty query returns balanced mix across all 3 engines capped at 25.
	emptyChoices := b.searchCrossEngineVoices("", 25)
	if len(emptyChoices) == 0 || len(emptyChoices) > 25 {
		t.Fatalf("unexpected empty choice count: %d", len(emptyChoices))
	}
	var sawOJT, sawChibi, sawVV bool
	for _, c := range emptyChoices {
		cs := c.(discord.AutocompleteChoiceString)
		switch {
		case strings.HasPrefix(cs.Value, "openjtalk:"):
			sawOJT = true
		case strings.HasPrefix(cs.Value, "chibi:"):
			sawChibi = true
		case strings.HasPrefix(cs.Value, "voicevox:"):
			sawVV = true
		}
	}
	if !sawOJT || !sawChibi || !sawVV {
		t.Fatalf("expected all 3 engines in empty autocomplete choices: ojt=%v chibi=%v vv=%v", sawOJT, sawChibi, sawVV)
	}

	// Query matching across engines.
	vvChoices := b.searchCrossEngineVoices("ずんだもん", 25)
	if len(vvChoices) == 0 {
		t.Fatal("expected zundamon matches")
	}
	if !strings.HasPrefix(vvChoices[0].(discord.AutocompleteChoiceString).Value, "voicevox:") {
		t.Fatalf("unexpected first zundamon match: %+v", vvChoices[0])
	}

	// Parse prefixed, display-name, and speaker-name inputs.
	prov, vID, sID, _, err := b.parseCrossEngineVoiceSelection("chibi:yamato")
	if err != nil || prov != speech.ProviderChibi || vID != "yamato" {
		t.Fatalf("parse chibi:yamato failed: prov=%s vID=%s err=%v", prov, vID, err)
	}
	prov, _, sID, _, err = b.parseCrossEngineVoiceSelection("ずんだもん")
	if err != nil || prov != speech.ProviderVoicevox || sID != 3 {
		t.Fatalf("parse speaker name failed: prov=%s sID=%d err=%v", prov, sID, err)
	}

	// Patch preserves speed & converts pitch across engines.
	alpha := 0.52
	if err := st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: "", UserID: "u-patch", Provider: speech.ProviderOpenJTalk,
		VoiceID: "mei_normal", SpeedScale: 1.35, PitchScale: 6.0, AlphaScale: &alpha,
	}); err != nil {
		t.Fatal(err)
	}
	newVoice := "chibi:yamato"
	updated, _, src, notice, err := b.patchUserVoice(ctx, "g-patch", "u-patch", &newVoice, nil)
	if err != nil {
		t.Fatalf("patchUserVoice voice only: %v", err)
	}
	if updated.Provider != speech.ProviderChibi || updated.VoiceID != "yamato" || updated.SpeedScale != 1.35 || updated.PitchScale != 3.0 || updated.AlphaScale != nil {
		t.Fatalf("unexpected patched request: %+v src=%s notice=%s", updated, src, notice)
	}

	// Patch speed only preserves voice and pitch.
	newSpeed := 1.55
	updated2, _, _, _, err := b.patchUserVoice(ctx, "g-patch", "u-patch", nil, &newSpeed)
	if err != nil {
		t.Fatalf("patchUserVoice speed only: %v", err)
	}
	if updated2.Provider != speech.ProviderChibi || updated2.VoiceID != "yamato" || updated2.SpeedScale != 1.55 || updated2.PitchScale != 3.0 {
		t.Fatalf("unexpected speed-only patched request: %+v", updated2)
	}
}

func TestDictMemberPermissionsAndAutocomplete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	plain, err := b.saveDictEntry(ctx, "g-dict", "u1", "VRChat", "ブイアールチャット", false, 100)
	if err != nil {
		t.Fatalf("save plain dict entry: %v", err)
	}
	regexEnt, err := b.saveDictEntry(ctx, "g-dict", "admin", `w{3,}`, "わらわら", true, 200)
	if err != nil {
		t.Fatalf("save regex dict entry: %v", err)
	}
	entries, err := st.ListTTSDictEntries(ctx, "g-dict")
	if err != nil {
		t.Fatal(err)
	}

	// Regular member can remove plain word by name or ID.
	if got, errMsg := b.resolveDictRemovalTarget(entries, "VRChat", false); errMsg != "" || got == nil || got.EntryID != plain.EntryID {
		t.Fatalf("member remove plain by word failed: got=%+v errMsg=%q", got, errMsg)
	}
	if got, errMsg := b.resolveDictRemovalTarget(entries, fmt.Sprintf("#%d", plain.EntryID), false); errMsg != "" || got == nil || got.EntryID != plain.EntryID {
		t.Fatalf("member remove plain by #id failed: got=%+v errMsg=%q", got, errMsg)
	}
	// Regular member CANNOT remove regex rule.
	if got, errMsg := b.resolveDictRemovalTarget(entries, regexEnt.Pattern, false); got != nil || errMsg != errMsgDictRegexPerm {
		t.Fatalf("expected member regex delete rejected, got=%+v errMsg=%q", got, errMsg)
	}
	if got, errMsg := b.resolveDictRemovalTarget(entries, strconv.FormatInt(regexEnt.EntryID, 10), false); got != nil || errMsg != errMsgDictRegexPerm {
		t.Fatalf("expected member regex delete by ID rejected, got=%+v errMsg=%q", got, errMsg)
	}
	// Admin CAN remove regex rule.
	if got, errMsg := b.resolveDictRemovalTarget(entries, regexEnt.Pattern, true); errMsg != "" || got == nil || got.EntryID != regexEnt.EntryID {
		t.Fatalf("expected admin regex delete allowed, got=%+v errMsg=%q", got, errMsg)
	}
}

func TestMessageIgnorePrefixAndVCMembersOnly(t *testing.T) {
	for _, ignored := range []string{"", "   ", "/join", ";muted note", "；全角ミュート"} {
		if !shouldIgnoreTTSMessage(ignored) {
			t.Fatalf("expected %q to be ignored", ignored)
		}
	}
	for _, spoken := range []string{"こんにちは", "1+1=2"} {
		if shouldIgnoreTTSMessage(spoken) {
			t.Fatalf("expected %q to be spoken", spoken)
		}
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	guildID := snowflake.ID(800)
	vcID := snowflake.ID(801)
	tcID := snowflake.ID(802)
	inVCUser := snowflake.ID(10)
	outsideUser := snowflake.ID(20)

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote}}, st, nil, nil)
	b.Pipeline().SetVoiceManager(fakeVoiceMgr{}, snowflake.ID(999))
	defer func() { _ = b.Shutdown(ctx) }()

	if err := st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: guildID.String(), DefaultProvider: speech.ProviderOpenJTalk, DefaultVoiceID: speech.DefaultOpenJTalkVoiceID,
		SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90, AutoReadTextInVoice: true, ReadVCMembersOnly: true, AllowMemberDict: true,
	}); err != nil {
		t.Fatal(err)
	}

	ready := make(chan error, 1)
	if err := b.Pipeline().Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{inVCUser: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatal(err)
	}
	<-ready

	if b.handleIncomingGuildMessage(guildID, tcID, inVCUser, false, false, ";secret") {
		t.Fatal("expected semicolon-prefixed message ignored")
	}
	if b.handleIncomingGuildMessage(guildID, tcID, inVCUser, false, false, "；全角") {
		t.Fatal("expected fullwidth semicolon-prefixed message ignored")
	}
	if b.handleIncomingGuildMessage(guildID, tcID, outsideUser, false, false, "hello") {
		t.Fatal("expected non-VC member message skipped when ReadVCMembersOnly is true")
	}
	if !b.handleIncomingGuildMessage(guildID, tcID, inVCUser, false, false, "hello") {
		t.Fatal("expected VC member message accepted")
	}
}

func TestTelemetryOwnerAuthzAndSleepSafeSampling(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	az := authz.NewAuthorizer(st, []snowflake.ID{100}, nil)
	az.SyncApplication(&discord.Application{
		Owner: &discord.User{ID: 101},
	})

	b := NewBot(Config{
		OwnerGuildID: 1129636085207683092,
		Voicevox: VoicevoxConfig{
			Mode:      speech.VoicevoxModeEmbedded,
			Bin:       "/nonexistent/voicevox-go",
			StopGrace: 50 * time.Millisecond,
		},
	}, st, az, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	if !b.isOwner(100) || !b.isOwner(101) {
		t.Fatal("expected static and synced application owners to pass isOwner")
	}
	if b.isOwner(999) {
		t.Fatal("expected non-owner rejected by isOwner")
	}

	snap, err := b.SampleAndTelemetrySnapshot(ctx)
	if err != nil {
		t.Fatalf("SampleAndTelemetrySnapshot failed: %v", err)
	}
	if snap.Runtime.VoicevoxRunning || snap.Runtime.OJTRunning {
		t.Fatalf("telemetry sampling must never wake sleeping workers: %+v", snap.Runtime)
	}
	if snap.Runtime.Residency.Tier != speech.TierSleep.String() {
		t.Fatalf("expected sleep tier, got %q", snap.Runtime.Residency.Tier)
	}
}

func TestLazyRandomVoiceAssignmentImmutabilityOverrideAndReroll(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	guildID := "g-rand"
	if err := st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID:             guildID,
		DefaultProvider:     speech.ProviderOpenJTalk,
		DefaultVoiceID:      speech.DefaultOpenJTalkVoiceID,
		AutoAssignOpenJTalk: true,
		StyleID:             speech.DefaultStyleID,
		SpeedScale:          1.0,
		VolumePercent:       100,
		MaxChars:            90,
		AutoReadTextInVoice: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Read-only lookup before first speech returns guild_auto_pending without persisting.
	_, _, srcPending, err := b.resolveUserSynthesisRequest(ctx, guildID, "u1")
	if err != nil || srcPending != "guild_auto_pending" {
		t.Fatalf("expected guild_auto_pending before first speech, got %q err=%v", srcPending, err)
	}
	if saved, _ := st.GetTTSUserPref(ctx, guildID, "u1"); saved != nil {
		t.Fatalf("expected no DB row persisted on read-only lookup, got %+v", saved)
	}

	// First 6 distinct users each get unique voices from the 6-voice Open JTalk clear pool!
	assigned := make(map[string]bool)
	var u1Voice string
	for i := 1; i <= 6; i++ {
		uid := fmt.Sprintf("u%d", i)
		req, _, src, err := b.resolveOrAssignUserSynthesisRequest(ctx, guildID, uid)
		if err != nil || src != "guild_auto_assigned" {
			t.Fatalf("user %s first assignment failed: src=%q err=%v", uid, src, err)
		}
		if assigned[req.VoiceID] {
			t.Fatalf("expected collision-free initial assignment, duplicate %q for %s", req.VoiceID, uid)
		}
		assigned[req.VoiceID] = true
		if uid == "u1" {
			u1Voice = req.VoiceID
		}
	}

	// Subsequent lookups for u1 remain immutable.
	reqAgain, _, srcAgain, err := b.resolveOrAssignUserSynthesisRequest(ctx, guildID, "u1")
	if err != nil || srcAgain != "guild_auto_assigned" || reqAgain.VoiceID != u1Voice {
		t.Fatalf("expected u1 voice immutable (%q), got %q src=%q err=%v", u1Voice, reqAgain.VoiceID, srcAgain, err)
	}

	// Reroll picks a different voice and keeps IsAuto=true when no manual global pref exists.
	rerolled, _, srcReroll, notice, err := b.rerollUserRandomVoice(ctx, guildID, "u1")
	if err != nil || srcReroll != "guild_auto_assigned" || rerolled.VoiceID == u1Voice || !strings.Contains(notice, "引き直しました") {
		t.Fatalf("unexpected reroll result: voice=%q (was %q) src=%q notice=%q err=%v", rerolled.VoiceID, u1Voice, srcReroll, notice, err)
	}

	// Manual /voice override sets IsAuto=false and persists across auto_assign=OFF.
	manualVoice := "chibi:yamato"
	_, _, srcManual, _, err := b.patchUserVoice(ctx, guildID, "u2", &manualVoice, nil)
	if err != nil || srcManual != "global_pref" {
		t.Fatalf("manual patch failed: src=%q err=%v", srcManual, err)
	}
	u2Pref, _ := st.GetTTSUserPref(ctx, "", "u2")
	if u2Pref == nil || u2Pref.IsAuto {
		t.Fatalf("expected manual override IsAuto=false, got %+v", u2Pref)
	}

	// Turning auto_assign OFF reverts u1 (IsAuto=true) to guild default, while keeping u2's manual override.
	cfg, _ := st.GetTTSGuildSettings(ctx, guildID)
	cfg.AutoAssignOpenJTalk = false
	_ = st.UpsertTTSGuildSettings(ctx, cfg)
	b.invalidateGuildSettings(guildID)

	u1Off, _, srcU1Off, err := b.resolveUserSynthesisRequest(ctx, guildID, "u1")
	if err != nil || srcU1Off != "guild_default" || u1Off.VoiceID != speech.DefaultOpenJTalkVoiceID {
		t.Fatalf("expected u1 auto pref ignored when auto_assign=OFF, got voice=%q src=%q err=%v", u1Off.VoiceID, srcU1Off, err)
	}
	u2Off, _, srcU2Off, err := b.resolveUserSynthesisRequest(ctx, guildID, "u2")
	if err != nil || srcU2Off != "global_pref" || u2Off.Provider != speech.ProviderChibi || u2Off.VoiceID != "yamato" {
		t.Fatalf("expected u2 manual override preserved when auto_assign=OFF, got req=%+v src=%q err=%v", u2Off, srcU2Off, err)
	}

	// Reroll for a user with a manual global pref writes a manual guild override (IsAuto=false) so other guilds stay intact.
	u2Reroll, _, srcU2Reroll, _, err := b.rerollUserRandomVoice(ctx, guildID, "u2")
	if err != nil || srcU2Reroll != "guild_override" || u2Reroll.Provider != speech.ProviderOpenJTalk {
		t.Fatalf("expected guild_override on reroll with manual global pref, got req=%+v src=%q err=%v", u2Reroll, srcU2Reroll, err)
	}
	u2GlobalStill, _ := st.GetTTSUserPref(ctx, "", "u2")
	if u2GlobalStill == nil || u2GlobalStill.Provider != speech.ProviderChibi || u2GlobalStill.VoiceID != "yamato" {
		t.Fatalf("expected u2 global pref untouched, got %+v", u2GlobalStill)
	}

	// Card renders (自動割り当て) indicator and reroll button.
	card := ttsui.BuildVoiceCard(rerolled, toGuildSettingsView(cfg), "guild_auto_assigned", "メイ（ノーマル）", "", "", nil, nil, 0, nil)
	rawCard, _ := json.Marshal(card)
	if !strings.Contains(string(rawCard), "自動割り当て") || !strings.Contains(string(rawCard), ttsui.CustomIDVoiceReroll) {
		t.Fatalf("expected voice card to show auto-assign indicator and reroll button: %s", string(rawCard))
	}
}

func TestComponentRouterModalRoutesNotAutoDeferred(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	modalRoutes := []string{
		ttsui.CustomIDVoiceEdit,
		ttsui.CustomIDSettingsEdit,
		"tts:profile:edit",
		ttsui.CustomIDDictAddPrefix + "0",
		ttsui.CustomIDDictRemovePrefix + "0",
	}
	for _, id := range modalRoutes {
		if !b.componentRouter.IsModalRoute(id) {
			t.Fatalf("expected modal route %q marked OpensModal=true", id)
		}
	}

	nonModalRoutes := []string{
		ttsui.CustomIDJoinSkip,
		ttsui.CustomIDJoinOpenVoice,
		ttsui.CustomIDVoiceReroll,
		ttsui.CustomIDSettingsToggleProvider,
		ttsui.CustomIDDictPagePrefix + "1",
		ttsui.CustomIDTelemetryWindow24h,
		ttsui.CustomIDTelemetryRefreshPrefix + "current",
	}
	for _, id := range nonModalRoutes {
		if b.componentRouter.IsModalRoute(id) {
			t.Fatalf("expected non-modal route %q marked OpensModal=false", id)
		}
	}
}

func TestTTSRejectsNaNAndInfParams(t *testing.T) {
	nan := math.NaN()
	inf := math.Inf(1)
	if _, _, err := validateVoiceSetParams(speech.ProviderOpenJTalk, &nan, nil); err == nil {
		t.Fatal("expected NaN pitch rejected")
	}
	if _, _, err := validateVoiceSetParams(speech.ProviderOpenJTalk, &inf, nil); err == nil {
		t.Fatal("expected Inf pitch rejected")
	}
	if _, _, err := validateVoiceSetParams(speech.ProviderOpenJTalk, nil, &nan); err == nil {
		t.Fatal("expected NaN alpha rejected")
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)
	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	if _, _, _, _, err := b.patchUserVoice(ctx, "g1", "u1", nil, &nan); err == nil {
		t.Fatal("expected NaN speed rejected by patchUserVoice")
	}
	if _, _, _, _, err := b.patchUserVoice(ctx, "g1", "u1", nil, &inf); err == nil {
		t.Fatal("expected Inf speed rejected by patchUserVoice")
	}
}

func TestNewGuildDefaultsToVoicevoxWhilePreservingExistingOpenJTalk(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{Voicevox: VoicevoxConfig{Mode: speech.VoicevoxModeRemote}}, st, nil, nil)
	defer func() { _ = b.Shutdown(ctx) }()

	// Unconfigured guild resolves to VOICEVOX StyleID=3 (Zundamon Normal).
	reqNew, cfgNew, srcNew, err := b.resolveUserSynthesisRequest(ctx, "guild-brand-new", "user-1")
	if err != nil {
		t.Fatalf("resolveUserSynthesisRequest new guild: %v", err)
	}
	if srcNew != "guild_default" || cfgNew.DefaultProvider != speech.ProviderVoicevox ||
		reqNew.Provider != speech.ProviderVoicevox || reqNew.StyleID != speech.DefaultStyleID {
		t.Fatalf("expected new guild VOICEVOX default (style=%d), got req=%+v cfg=%+v src=%q",
			speech.DefaultStyleID, reqNew, cfgNew, srcNew)
	}
	if got := b.resolveAutocompleteProvider(ctx, "guild-brand-new", "user-1", "settings", ""); got != speech.ProviderVoicevox {
		t.Fatalf("expected autocomplete provider voicevox for new guild, got %q", got)
	}

	// Existing guild configured as Open JTalk stays Open JTalk untouched.
	if err := st.UpsertTTSGuildSettings(ctx, store.TTSGuildSettings{
		GuildID: "guild-legacy-ojt", DefaultProvider: speech.ProviderOpenJTalk, DefaultVoiceID: speech.DefaultOpenJTalkVoiceID,
		StyleID: speech.DefaultStyleID, SpeedScale: 1.0, VolumePercent: 100, MaxChars: 90, AutoReadTextInVoice: true,
	}); err != nil {
		t.Fatal(err)
	}
	reqOld, _, srcOld, err := b.resolveUserSynthesisRequest(ctx, "guild-legacy-ojt", "user-2")
	if err != nil {
		t.Fatalf("resolveUserSynthesisRequest legacy guild: %v", err)
	}
	if srcOld != "guild_default" || reqOld.Provider != speech.ProviderOpenJTalk || reqOld.VoiceID != speech.DefaultOpenJTalkVoiceID {
		t.Fatalf("expected existing Open JTalk guild preserved, got req=%+v src=%q", reqOld, srcOld)
	}
}
