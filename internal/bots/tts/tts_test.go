package tts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
	b := NewBot(Config{VoicevoxMode: speech.VoicevoxModeRemote, VoicevoxURL: "http://127.0.0.1:1"}, st, guildguard.New(nil, nil), nil)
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
	b2 := NewBot(Config{VoicevoxMode: speech.VoicevoxModeRemote, VoicevoxURL: "http://127.0.0.1:1"}, st, guildguard.New(nil, nil), nil)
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
		VoicevoxMode:      speech.VoicevoxModeEmbedded,
		VoicevoxBin:       os.Args[0],
		VoicevoxVVMTier:   "commercial",
		VoicevoxStopGrace: 100 * time.Millisecond,
	}, st, guildguard.New(nil, nil), nil)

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
