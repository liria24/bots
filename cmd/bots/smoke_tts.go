package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/bots/tts"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

type smokeVoiceConn struct {
	voice.Conn
}

func (smokeVoiceConn) Open(_ context.Context, _ snowflake.ID, _, _ bool) error { return nil }
func (smokeVoiceConn) Close(_ context.Context)                                 {}
func (smokeVoiceConn) SetOpusFrameProvider(_ voice.OpusFrameProvider)          {}
func (smokeVoiceConn) Gateway() voice.Gateway                                  { return nil }
func (smokeVoiceConn) UDP() voice.UDPConn                                      { return nil }

type smokeVoiceMgr struct{}

func (smokeVoiceMgr) CreateConn(_ snowflake.ID) voice.Conn { return smokeVoiceConn{} }
func (smokeVoiceMgr) GetConn(_ snowflake.ID) voice.Conn    { return smokeVoiceConn{} }
func (smokeVoiceMgr) Close(_ context.Context)              {}

func runSmokeTTS() error {
	if ld := os.Getenv("LD_PRELOAD"); ld != "" {
		return fmt.Errorf("parent LD_PRELOAD must be empty, got %q", ld)
	}

	cfg, err := LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg.VoicevoxMode != speech.VoicevoxModeEmbedded {
		return fmt.Errorf("expected embedded voicevox mode, got %q", cfg.VoicevoxMode)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cCancel()
		_ = st.Close(cCtx)
	}()

	ttsBot := tts.NewBot(tts.Config{
		VoicevoxMode:         cfg.VoicevoxMode,
		VoicevoxBin:          cfg.VoicevoxBin,
		VoicevoxUnixSocket:   cfg.VoicevoxUnixSocket,
		VoicevoxModelsDir:    cfg.VoicevoxModelsDir,
		VoicevoxVVMTier:      cfg.VoicevoxVVMTier,
		VoicevoxVVMTierSet:   cfg.VoicevoxVVMTierSet,
		VoicevoxLazyCacheDir: cfg.VoicevoxLazyCacheDir,
		VoicevoxVVMBaseURL:   cfg.VoicevoxVVMBaseURL,
		VoicevoxMaxRSSMB:     cfg.VoicevoxMaxRSSMB,
		VoicevoxIdleTTL:      cfg.VoicevoxIdleTTL,
		VoicevoxStopGrace:    cfg.VoicevoxStopGrace,
		OpenJTalkBin:         cfg.OpenJTalkBin,
		OpenJTalkWorkerBin:   cfg.OpenJTalkWorkerBin,
		OpenJTalkUnixSocket:  cfg.OpenJTalkUnixSocket,
		OpenJTalkDicDir:      cfg.OpenJTalkDicDir,
		OpenJTalkVoiceDir:    cfg.OpenJTalkVoiceDir,
		OpenJTalkConcurrency: cfg.OpenJTalkConcurrency,
		OpenJTalkIdleTTL:     cfg.OpenJTalkIdleTTL,
		OpenJTalkStopGrace:   cfg.OpenJTalkStopGrace,
		ChibiModelsDir:       cfg.ChibiModelsDir,
		ChibiIdleTTL:         cfg.ChibiIdleTTL,
		ChibiStopGrace:       cfg.ChibiStopGrace,
		ChibiMaxConcurrency:  cfg.ChibiMaxConcurrency,
		SingleEngineMode:     cfg.TTSSingleEngineMode,
		LogLevel:             cfg.LogLevel,
	}, st, nil, guildguard.New(nil, logger), logger)
	defer func() {
		sCtx, sCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer sCancel()
		_ = ttsBot.Shutdown(sCtx)
	}()

	// 1. Startup --dump-speakers catalog sync (must leave 0 running voicevox-go processes).
	if err := ttsBot.SyncEmbeddedCatalogOnStartup(ctx); err != nil {
		return fmt.Errorf("startup catalog sync: %w", err)
	}
	styleCount := len(ttsBot.Catalog().All())
	if styleCount <= 10 {
		return fmt.Errorf("expected > 10 catalog styles after --dump-speakers (tier=%q), got %d", cfg.VoicevoxVVMTier, styleCount)
	}
	if procs, err := findVoicevoxProcesses(); err != nil {
		return fmt.Errorf("scan /proc after catalog sync: %w", err)
	} else if len(procs) != 0 {
		return fmt.Errorf("expected 0 voicevox-go processes after catalog sync, found %+v", procs)
	}
	fmt.Printf("smoke-tts: catalog sync OK (%d styles, 0 running voicevox-go)\n", styleCount)

	// 2. Open JTalk synthesis uses resident ojt-worker and must NOT spawn voicevox-go.
	ojtBlob, ojtHit, err := ttsBot.Router().Synthesize(ctx, speech.SynthesisRequest{
		Provider:      speech.ProviderOpenJTalk,
		VoiceID:       speech.DefaultOpenJTalkVoiceID,
		Text:          "テストです",
		SpeedScale:    1.0,
		VolumePercent: 100,
	})
	if err != nil || len(ojtBlob) == 0 {
		return fmt.Errorf("openjtalk synthesize failed: hit=%v len=%d err=%w", ojtHit, len(ojtBlob), err)
	}
	if !ttsBot.OpenJTalk().UsingWorker() {
		return errors.New("expected OpenJTalkProvider to use resident ojt-worker")
	}
	ojtProcs, err := findOpenJTalkWorkerProcesses()
	if err != nil {
		return fmt.Errorf("scan /proc for ojt-worker: %w", err)
	}
	if len(ojtProcs) != 1 {
		return fmt.Errorf("expected exactly 1 ojt-worker process, found %+v", ojtProcs)
	}
	ojtChild := ojtProcs[0]
	if ojtChild.State == "Z" {
		return fmt.Errorf("ojt-worker process %d is a zombie", ojtChild.PID)
	}
	euid := currentProcEUID()
	wantUID := euid
	if euid == 0 {
		wantUID = speech.VoicevoxUID
	}
	if ojtChild.UID != wantUID {
		return fmt.Errorf("expected ojt-worker UID %d (parent euid=%d), got %d", wantUID, euid, ojtChild.UID)
	}
	if ojtChild.EnvironReadable {
		for _, kv := range ojtChild.Environ {
			for _, forbidden := range []string{"TTS_DISCORD_TOKEN=", "LIRIA_DISCORD_TOKEN=", "VRCITEMS_DISCORD_TOKEN=", "VRCITEMS_CLIENT_SECRET=", "OAUTH_STATE_SECRET=", "OIDC_SERVICES_JSON="} {
				if strings.HasPrefix(kv, forbidden) {
					return fmt.Errorf("secret leaked to ojt-worker environ: %s", forbidden)
				}
			}
		}
	}
	if procs, err := findVoicevoxProcesses(); err != nil {
		return fmt.Errorf("scan /proc after openjtalk: %w", err)
	} else if len(procs) != 0 {
		return fmt.Errorf("expected 0 voicevox-go processes after openjtalk, found %+v", procs)
	}
	if ttsBot.Chibi().IsLoaded() {
		return errors.New("expected Chibi-TTS unloaded after startup and Open JTalk synthesis")
	}
	fmt.Printf("smoke-tts: openjtalk OK (%d opus bytes, pid=%d, uid=%d, 0 running voicevox-go, chibi unloaded)\n", len(ojtBlob), ojtChild.PID, ojtChild.UID)

	// 2.5. Chibi-TTS lazy mmap load, real int8 synthesis (with fraction preprocessing), cache hit, and unload.
	chibiReq := speech.SynthesisRequest{
		Provider:      speech.ProviderChibi,
		VoiceID:       speech.DefaultChibiVoiceID,
		Text:          "本日は1/4の確率で晴れです",
		SpeedScale:    1.0,
		VolumePercent: 100,
	}
	chibiBlob, chibiHit, err := ttsBot.Router().Synthesize(ctx, chibiReq)
	if err != nil || len(chibiBlob) == 0 || chibiHit {
		return fmt.Errorf("chibi synthesize failed: hit=%v len=%d err=%w", chibiHit, len(chibiBlob), err)
	}
	if !ttsBot.Chibi().IsLoaded() {
		return errors.New("expected Chibi-TTS loaded after first synthesis")
	}
	if procs, err := findVoicevoxProcesses(); err != nil {
		return fmt.Errorf("scan /proc after chibi: %w", err)
	} else if len(procs) != 0 {
		return fmt.Errorf("expected 0 voicevox-go processes after chibi, found %+v", procs)
	}
	if _, hit2, err := ttsBot.Router().Synthesize(ctx, chibiReq); err != nil || !hit2 {
		return fmt.Errorf("expected chibi cache hit on repeat: hit=%v err=%w", hit2, err)
	}
	ttsBot.Chibi().UnloadNow()
	if ttsBot.Chibi().IsLoaded() {
		return errors.New("expected Chibi-TTS unloaded after UnloadNow")
	}
	fmt.Printf("smoke-tts: chibi OK (%d opus bytes, cache hit verified, unmapped, 0 running voicevox-go)\n", len(chibiBlob))

	// 3. Join stub VC + VOICEVOX synthesis spawns voicevox-go on demand.
	ttsBot.Pipeline().SetVoiceManager(smokeVoiceMgr{}, snowflake.ID(999))
	ready := make(chan error, 1)
	if err := ttsBot.Pipeline().Join(ctx, snowflake.ID(1), snowflake.ID(10), snowflake.ID(100), map[snowflake.ID]struct{}{snowflake.ID(42): {}}, func(err error) {
		ready <- err
	}); err != nil {
		return fmt.Errorf("pipeline join: %w", err)
	}
	if err := <-ready; err != nil {
		return fmt.Errorf("pipeline join open: %w", err)
	}

	vvBlob, vvHit, err := ttsBot.Router().Synthesize(ctx, speech.SynthesisRequest{
		Provider:      speech.ProviderVoicevox,
		StyleID:       speech.DefaultStyleID,
		Text:          "ずんだもんです",
		SpeedScale:    1.0,
		VolumePercent: 100,
	})
	if err != nil || len(vvBlob) == 0 {
		return fmt.Errorf("voicevox synthesize failed: hit=%v len=%d err=%w", vvHit, len(vvBlob), err)
	}

	procs, err := findVoicevoxProcesses()
	if err != nil {
		return fmt.Errorf("scan /proc after voicevox: %w", err)
	}
	if len(procs) != 1 {
		return fmt.Errorf("expected exactly 1 voicevox-go process, found %+v", procs)
	}
	child := procs[0]
	if child.State == "Z" {
		return fmt.Errorf("voicevox-go process %d is a zombie", child.PID)
	}

	if child.UID != wantUID {
		return fmt.Errorf("expected voicevox-go UID %d (parent euid=%d), got %d", wantUID, euid, child.UID)
	}

	// Verify /v1/status reports jemalloc allocator and applied residency policy.
	sup := ttsBot.VoicevoxSupervisor()
	if sup == nil {
		return errors.New("expected non-nil VoicevoxSupervisor")
	}
	if err := ttsBot.Residency().ApplyCurrentPolicy(ctx); err != nil {
		return fmt.Errorf("apply residency policy: %w", err)
	}
	expectedPolicy := ttsBot.Residency().CurrentPolicy()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/v1/status", nil)
	if err != nil {
		return err
	}
	resp, err := sup.HTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("GET /v1/status: %w", err)
	}
	statusBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET /v1/status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(statusBody)))
	}
	var stResp struct {
		Allocator           string  `json:"allocator"`
		BaseSlots           int     `json:"base_slots"`
		MaxSlots            int     `json:"max_slots"`
		BaseIdleTTLSeconds  float64 `json:"base_idle_ttl_seconds"`
		BurstIdleTTLSeconds float64 `json:"burst_idle_ttl_seconds"`
		MaxRSSMB            int     `json:"max_rss_mb"`
		PurgeOnEvict        bool    `json:"purge_on_evict"`
		FreeOSMemOnIdle     bool    `json:"free_os_mem_on_idle"`
	}
	if err := json.Unmarshal(statusBody, &stResp); err != nil {
		return fmt.Errorf("decode /v1/status: %w (%s)", err, string(statusBody))
	}
	if !strings.Contains(strings.ToLower(stResp.Allocator), "jemalloc") {
		return fmt.Errorf("expected jemalloc allocator in /v1/status, got %q (body: %s)", stResp.Allocator, string(statusBody))
	}
	if stResp.BaseSlots != expectedPolicy.BaseSlots ||
		stResp.MaxSlots != expectedPolicy.MaxSlots ||
		stResp.BaseIdleTTLSeconds != expectedPolicy.BaseIdleTTLSeconds ||
		stResp.BurstIdleTTLSeconds != expectedPolicy.BurstIdleTTLSeconds ||
		stResp.MaxRSSMB != expectedPolicy.MaxRSSMB ||
		stResp.PurgeOnEvict != expectedPolicy.PurgeOnEvict ||
		stResp.FreeOSMemOnIdle != expectedPolicy.FreeOSMemOnIdle {
		return fmt.Errorf("unexpected /v1/status pool policy: got=%+v want=%+v (body: %s)", stResp, expectedPolicy, string(statusBody))
	}

	envCheck := "skipped (EACCES)"
	if child.EnvironReadable {
		envCheck = "verified"
		for _, kv := range child.Environ {
			for _, forbidden := range []string{"TTS_DISCORD_TOKEN=", "LIRIA_DISCORD_TOKEN=", "VRCITEMS_DISCORD_TOKEN=", "VRCITEMS_CLIENT_SECRET=", "OAUTH_STATE_SECRET=", "OIDC_SERVICES_JSON="} {
				if strings.HasPrefix(kv, forbidden) {
					return fmt.Errorf("secret leaked to voicevox-go environ: %s", forbidden)
				}
			}
		}
	}
	fmt.Printf("smoke-tts: voicevox OK (%d opus bytes, pid=%d, uid=%d, allocator=%s, max_slots=%d, base_idle_ttl=%.0fs, env=%s)\n",
		len(vvBlob), child.PID, child.UID, stResp.Allocator, stResp.MaxSlots, stResp.BaseIdleTTLSeconds, envCheck)

	telSnap, err := ttsBot.TelemetrySnapshot(ctx)
	if err != nil {
		return fmt.Errorf("telemetry snapshot: %w", err)
	}
	vvTel := telSnap.CurrentWindow.Providers[speech.ProviderVoicevox]
	if vvTel.Requests < 1 || vvTel.AudioMsSum <= 0 || vvTel.VVMLoads < 1 {
		return fmt.Errorf("unexpected voicevox telemetry after synthesis: %+v", vvTel)
	}
	if !telSnap.Runtime.VoicevoxRunning {
		return errors.New("expected telemetry runtime voicevox_running=true while active")
	}
	fmt.Printf("smoke-tts: telemetry OK (vv_requests=%d, vv_audio_ms=%d, vv_vvm_loads=%d, vv_rtf=%.3f)\n",
		vvTel.Requests, vvTel.AudioMsSum, vvTel.VVMLoads, vvTel.RTF)

	// 4. Leave all VCs -> voicevox-go and ojt-worker must exit cleanly after stop grace.
	if !ttsBot.Pipeline().Leave(ctx, snowflake.ID(1)) {
		return errors.New("pipeline leave returned false")
	}
	ojtSup := ttsBot.OpenJTalk().Supervisor()
	waitGrace := max(cfg.VoicevoxStopGrace, cfg.OpenJTalkStopGrace)
	deadline := time.Now().Add(waitGrace + 10*time.Second)
	for time.Now().Before(deadline) {
		vvP, err := findVoicevoxProcesses()
		if err != nil {
			return fmt.Errorf("scan /proc waiting for voicevox exit: %w", err)
		}
		ojtP, err := findOpenJTalkWorkerProcesses()
		if err != nil {
			return fmt.Errorf("scan /proc waiting for ojt-worker exit: %w", err)
		}
		if len(vvP) == 0 && !sup.IsRunning() && len(ojtP) == 0 && (ojtSup == nil || !ojtSup.IsRunning()) {
			fmt.Println("smoke-tts: graceful stop OK (0 running voicevox-go, 0 running ojt-worker)")
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	remainingVV, _ := findVoicevoxProcesses()
	remainingOJT, _ := findOpenJTalkWorkerProcesses()
	return fmt.Errorf("timed out waiting for workers to exit after Leave (voicevox=%+v running=%v, ojt=%+v running=%v)",
		remainingVV, sup.IsRunning(), remainingOJT, ojtSup != nil && ojtSup.IsRunning())
}
