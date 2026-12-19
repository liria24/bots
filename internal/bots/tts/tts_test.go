package tts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

type fakeVoiceConn struct {
	voice.Conn
}

func (f *fakeVoiceConn) Open(_ context.Context, _ snowflake.ID, _, _ bool) error { return nil }
func (f *fakeVoiceConn) Close(_ context.Context)                                 {}
func (f *fakeVoiceConn) SetOpusFrameProvider(_ voice.OpusFrameProvider)          {}

type fakeVoiceMgr struct{}

func (fakeVoiceMgr) CreateConn(_ snowflake.ID) voice.Conn { return &fakeVoiceConn{} }
func (fakeVoiceMgr) GetConn(_ snowflake.ID) voice.Conn    { return &fakeVoiceConn{} }
func (fakeVoiceMgr) Close(_ context.Context)              {}

func TestTTSCommandsStructureAndLicenseAttribution(t *testing.T) {
	if defaultStatusMessage != "Let me in with /join" {
		t.Fatalf("unexpected default status message: %q", defaultStatusMessage)
	}

	cmds := buildSlashCommands()
	if len(cmds) != 7 {
		t.Fatalf("expected 7 top-level commands, got %d", len(cmds))
	}

	expectedNames := map[string]bool{
		"join": false, "leave": false, "skip": false, "speed": false, "volume": false, "tts": false, "help": false,
	}
	var ttsCmd *discord.SlashCommandCreate
	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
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
		if sc.Name == "tts" {
			copied := sc
			ttsCmd = &copied
		}
	}
	if ttsCmd == nil || len(ttsCmd.Options) != 4 {
		t.Fatalf("expected /tts with 4 options, got %+v", ttsCmd)
	}

	embed := buildHelpEmbed()
	var buf strings.Builder
	buf.WriteString(embed.Description)
	for _, f := range embed.Fields {
		buf.WriteString(f.Name)
		buf.WriteString(f.Value)
	}
	text := buf.String()
	for _, must := range []string{"CC BY 3.0", "Modified BSD", "MMDAgent Project Team", "Nagoya Institute of Technology", "Nara Institute of Science and Technology"} {
		if !strings.Contains(text, must) {
			t.Fatalf("help embed missing required license notice %q", must)
		}
	}
}

func TestParseVoiceSelectionAndValidationAndAutocomplete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	b := NewBot(Config{}, st, guildguard.New(nil, nil), nil)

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
	if got := b.resolveAutocompleteProvider(ctx, "g1", "u1", "guild-default", ""); got != speech.ProviderVoicevox {
		t.Fatalf("L-1: expected guild-default autocomplete provider voicevox, got %s", got)
	}
	_ = st.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID: "", UserID: "u1", Provider: speech.ProviderOpenJTalk, VoiceID: "mei_happy", SpeedScale: 1.0,
	})
	if got := b.resolveAutocompleteProvider(ctx, "g1", "u1", "set", ""); got != speech.ProviderOpenJTalk {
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

	b := NewBot(Config{VoicevoxURL: srv.URL}, st, guildguard.New(nil, nil), nil)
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

	// M-1: First TYPING_START prewarm fails (400) -> cooldown rolls back -> immediate retry succeeds!
	b.handleTypingStart(guildID, tcID, userVV, false)
	time.Sleep(80 * time.Millisecond)
	b.handleTypingStart(guildID, tcID, userVV, false)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(calls)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(calls) != 1 || !calls[0].Unclaimed || calls[0].StyleIDs[0] != 14 {
		mu.Unlock()
		t.Fatalf("M-1: expected retry after failed prewarm rollback to succeed, got %+v", calls)
	}
	mu.Unlock()

	// M-2: Closing DB causes settings lookup error -> resolveUserSynthesisRequest returns err and TYPING_START skips prewarm.
	_ = st.Close(ctx)
	if _, _, _, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), userVV.String()); err == nil {
		t.Fatal("M-2: expected error from resolveUserSynthesisRequest when store is closed")
	}
	callsBefore := verHits.Load()
	b.handleTypingStart(guildID, tcID, userVV, false)
	time.Sleep(50 * time.Millisecond)
	if verHits.Load() != callsBefore {
		t.Fatal("M-2: expected TYPING_START skipped on DB lookup error")
	}
}
