package main

import (
	"testing"
	"time"

	"github.com/liria24/bots/internal/speech"
)

func TestLoadConfigVoicevoxModeAndDefaults(t *testing.T) {
	t.Setenv("VOICEVOX_URL", "")
	t.Setenv("VOICEVOX_MODE", "")
	t.Setenv("VOICEVOX_BIN", "")
	t.Setenv("VOICEVOX_UNIX_SOCKET", "")
	t.Setenv("VOICEVOX_IDLE_TTL", "")
	t.Setenv("VOICEVOX_STOP_GRACE", "")
	t.Setenv("VOICEVOX_MAX_RSS_MB", "")
	t.Setenv("VOICEVOX_THREADS", "")
	t.Setenv("VOICEVOX_MAX_CONCURRENCY", "")
	t.Setenv("CHIBI_IDLE_TTL", "")
	t.Setenv("TTS_SINGLE_ENGINE_MODE", "")
	t.Setenv("OPEN_JTALK_WORKER_BIN", "")
	t.Setenv("OPEN_JTALK_IDLE_TTL", "")
	t.Setenv("OPEN_JTALK_STOP_GRACE", "")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.VoicevoxURL != "" {
		t.Fatalf("expected empty default VoicevoxURL, got %q", cfg.VoicevoxURL)
	}
	if cfg.VoicevoxMode != speech.VoicevoxModeEmbedded {
		t.Fatalf("expected embedded mode by default, got %q", cfg.VoicevoxMode)
	}
	if cfg.VoicevoxBin != speech.DefaultVoicevoxBin {
		t.Fatalf("unexpected VoicevoxBin: %q", cfg.VoicevoxBin)
	}
	if cfg.VoicevoxVVMTier != speech.DefaultVoicevoxVVMTier || cfg.VoicevoxVVMTierSet {
		t.Fatalf("expected default commercial tier (unset flag), got tier=%q set=%v", cfg.VoicevoxVVMTier, cfg.VoicevoxVVMTierSet)
	}
	if cfg.VoicevoxIdleTTL != speech.DefaultVoicevoxIdleTTL {
		t.Fatalf("expected %s idle TTL, got %s", speech.DefaultVoicevoxIdleTTL, cfg.VoicevoxIdleTTL)
	}
	if cfg.VoicevoxStopGrace != 15*time.Second {
		t.Fatalf("expected 15s stop grace, got %s", cfg.VoicevoxStopGrace)
	}
	if cfg.VoicevoxMaxRSSMB != speech.DefaultVoicevoxMaxRSSMB {
		t.Fatalf("expected %d MB max RSS, got %d", speech.DefaultVoicevoxMaxRSSMB, cfg.VoicevoxMaxRSSMB)
	}
	if cfg.VoicevoxThreads != speech.DefaultVoicevoxThreads {
		t.Fatalf("expected %d voicevox threads, got %d", speech.DefaultVoicevoxThreads, cfg.VoicevoxThreads)
	}
	if cfg.VoicevoxMaxConcurrency != speech.DefaultVoicevoxMaxConcurrency {
		t.Fatalf("expected %d voicevox max concurrency, got %d", speech.DefaultVoicevoxMaxConcurrency, cfg.VoicevoxMaxConcurrency)
	}
	if cfg.ChibiIdleTTL != speech.DefaultChibiIdleTTL {
		t.Fatalf("expected %s chibi idle TTL, got %s", speech.DefaultChibiIdleTTL, cfg.ChibiIdleTTL)
	}
	if !cfg.TTSSingleEngineMode {
		t.Fatal("expected TTS_SINGLE_ENGINE_MODE default true")
	}
	if cfg.OpenJTalkWorkerBin != speech.DefaultOpenJTalkWorkerBin {
		t.Fatalf("unexpected OpenJTalkWorkerBin: %q", cfg.OpenJTalkWorkerBin)
	}
	if cfg.OpenJTalkIdleTTL != speech.DefaultOpenJTalkIdleTTL || cfg.OpenJTalkStopGrace != 15*time.Second {
		t.Fatalf("unexpected OpenJTalk TTLs: idle=%s grace=%s", cfg.OpenJTalkIdleTTL, cfg.OpenJTalkStopGrace)
	}

	// Setting VOICEVOX_URL automatically selects remote mode.
	t.Setenv("VOICEVOX_URL", "https://voicevox.example.com")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig remote auto: %v", err)
	}
	if cfg.VoicevoxMode != speech.VoicevoxModeRemote {
		t.Fatalf("expected remote mode when VOICEVOX_URL is set, got %q", cfg.VoicevoxMode)
	}

	// Explicit VOICEVOX_MODE overrides URL auto-detection.
	t.Setenv("VOICEVOX_MODE", "embedded")
	t.Setenv("VOICEVOX_VVM_TIER", "")
	t.Setenv("VOICEVOX_IDLE_TTL", "90")
	t.Setenv("VOICEVOX_STOP_GRACE", "5s")
	t.Setenv("VOICEVOX_MAX_RSS_MB", "512")
	t.Setenv("VOICEVOX_THREADS", "2")
	t.Setenv("VOICEVOX_MAX_CONCURRENCY", "3")
	t.Setenv("TTS_SINGLE_ENGINE_MODE", "false")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig explicit override: %v", err)
	}
	if cfg.VoicevoxMode != speech.VoicevoxModeEmbedded {
		t.Fatalf("expected explicit embedded override, got %q", cfg.VoicevoxMode)
	}
	if cfg.VoicevoxVVMTier != "" || !cfg.VoicevoxVVMTierSet {
		t.Fatalf("expected explicit empty tier with VoicevoxVVMTierSet=true, got tier=%q set=%v", cfg.VoicevoxVVMTier, cfg.VoicevoxVVMTierSet)
	}
	if cfg.VoicevoxIdleTTL != 90*time.Second || cfg.VoicevoxStopGrace != 5*time.Second {
		t.Fatalf("unexpected durations: idle=%s grace=%s", cfg.VoicevoxIdleTTL, cfg.VoicevoxStopGrace)
	}
	if cfg.VoicevoxMaxRSSMB != 512 || cfg.TTSSingleEngineMode || cfg.VoicevoxThreads != 2 || cfg.VoicevoxMaxConcurrency != 3 {
		t.Fatalf("unexpected overrides: maxRSS=%d singleEngine=%v threads=%d maxConc=%d",
			cfg.VoicevoxMaxRSSMB, cfg.TTSSingleEngineMode, cfg.VoicevoxThreads, cfg.VoicevoxMaxConcurrency)
	}
	ttsCfg := cfg.TTSConfig()
	if ttsCfg.Voicevox.Threads != 2 || ttsCfg.Voicevox.MaxConcurrency != 3 {
		t.Fatalf("expected TTSConfig to propagate Voicevox threads/concurrency, got %+v", ttsCfg.Voicevox)
	}
}

func TestLoadConfigVoicevoxValidationErrors(t *testing.T) {
	t.Setenv("VOICEVOX_MODE", "invalid")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid VOICEVOX_MODE error")
	}

	t.Setenv("VOICEVOX_MODE", "embedded")
	t.Setenv("VOICEVOX_VVM_TIER", "bogus")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid VOICEVOX_VVM_TIER error")
	}

	t.Setenv("VOICEVOX_VVM_TIER", "full")
	t.Setenv("VOICEVOX_IDLE_TTL", "0s")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected non-positive VOICEVOX_IDLE_TTL error")
	}

	t.Setenv("VOICEVOX_IDLE_TTL", "180s")
	t.Setenv("VOICEVOX_STOP_GRACE", "-1s")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected negative VOICEVOX_STOP_GRACE error")
	}

	t.Setenv("VOICEVOX_STOP_GRACE", "10s")
	t.Setenv("VOICEVOX_MAX_RSS_MB", "0")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected non-positive VOICEVOX_MAX_RSS_MB error")
	}

	t.Setenv("VOICEVOX_MAX_RSS_MB", "340")
	t.Setenv("VOICEVOX_THREADS", "0")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected VOICEVOX_THREADS=0 rejected")
	}
	t.Setenv("VOICEVOX_THREADS", "5")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected VOICEVOX_THREADS=5 rejected")
	}
	t.Setenv("VOICEVOX_THREADS", "1")
	t.Setenv("VOICEVOX_MAX_CONCURRENCY", "0")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected VOICEVOX_MAX_CONCURRENCY=0 rejected")
	}
	t.Setenv("VOICEVOX_MAX_CONCURRENCY", "5")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected VOICEVOX_MAX_CONCURRENCY=5 rejected")
	}
}

func TestLoadConfigOwnerGuildID(t *testing.T) {
	t.Setenv("VOICEVOX_MODE", "embedded")
	t.Setenv("VOICEVOX_VVM_TIER", "commercial")
	t.Setenv("VOICEVOX_IDLE_TTL", "")
	t.Setenv("VOICEVOX_STOP_GRACE", "")
	t.Setenv("VOICEVOX_MAX_RSS_MB", "")

	t.Setenv("OWNER_GUILD_ID", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig empty OWNER_GUILD_ID: %v", err)
	}
	if cfg.OwnerGuildID != 0 {
		t.Fatalf("expected OwnerGuildID=0 when unset, got %d", cfg.OwnerGuildID)
	}

	t.Setenv("OWNER_GUILD_ID", "1129636085207683092")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig valid OWNER_GUILD_ID: %v", err)
	}
	if cfg.OwnerGuildID.String() != "1129636085207683092" {
		t.Fatalf("unexpected OwnerGuildID: %s", cfg.OwnerGuildID.String())
	}

	t.Setenv("OWNER_GUILD_ID", "not-a-snowflake")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid OWNER_GUILD_ID error")
	}
}
