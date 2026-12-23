package main

import (
	"cmp"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/bots/tts"
	"github.com/liria24/bots/internal/platform/oidc"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/speech"
	"github.com/liria24/bots/internal/vrcitems"
)

type AppConfig struct {
	HTTPAddr               string
	DataDir                string
	PublicBaseURL          string
	OIDCAudience           string
	OIDCServicesJSON       string
	OIDCServicesFile       string
	TelemetryBearerToken   string
	OAuthStateSecret       string
	OwnerGuildID           snowflake.ID
	LiriaToken             string
	LiriaOwnerUserIDs      []snowflake.ID
	VRCItemsToken          string
	VRCItemsClientID       snowflake.ID
	VRCItemsSecret         string
	VRCItemsMode           string
	VRCItemsSharding       bool
	VRCItemsShards         int
	BlockedShops           []string
	BlockedItems           []string
	TTSToken               string
	VoicevoxMode           string
	VoicevoxURL            string
	VoicevoxAPIKey         string
	VoicevoxBin            string
	VoicevoxUnixSocket     string
	VoicevoxModelsDir      string
	VoicevoxVVMTier        string
	VoicevoxVVMTierSet     bool
	VoicevoxLazyCacheDir   string
	VoicevoxVVMBaseURL     string
	VoicevoxMaxRSSMB       int
	VoicevoxThreads        int
	VoicevoxMaxConcurrency int
	VoicevoxIdleTTL        time.Duration
	VoicevoxStopGrace      time.Duration
	OpenJTalkBin           string
	OpenJTalkWorkerBin     string
	OpenJTalkUnixSocket    string
	OpenJTalkDicDir        string
	OpenJTalkVoiceDir      string
	OpenJTalkConcurrency   int
	OpenJTalkIdleTTL       time.Duration
	OpenJTalkStopGrace     time.Duration
	ChibiModelsDir         string
	ChibiIdleTTL           time.Duration
	ChibiStopGrace         time.Duration
	ChibiMaxConcurrency    int
	TTSSingleEngineMode    bool
	LogLevel               slog.Level
}

func LoadConfig() (AppConfig, error) {
	port := envOr("PORT", "8080")
	if !strings.Contains(port, ":") {
		port = ":" + port
	}

	var (
		ownerGuildID snowflake.ID
		err          error
	)
	if raw := strings.TrimSpace(os.Getenv("OWNER_GUILD_ID")); raw != "" {
		ownerGuildID, err = snowflake.Parse(raw)
		if err != nil {
			return AppConfig{}, fmt.Errorf("OWNER_GUILD_ID: %w", err)
		}
	}
	ownerUsers, err := parseSnowflakeList(os.Getenv("LIRIA_OWNER_USER_IDS"))
	if err != nil {
		return AppConfig{}, fmt.Errorf("LIRIA_OWNER_USER_IDS: %w", err)
	}

	var vrcClientID snowflake.ID
	if raw := strings.TrimSpace(os.Getenv("VRCITEMS_CLIENT_ID")); raw != "" {
		vrcClientID, err = snowflake.Parse(raw)
		if err != nil {
			return AppConfig{}, fmt.Errorf("VRCITEMS_CLIENT_ID: %w", err)
		}
	}

	mode := strings.ToLower(envOr("VRCITEMS_MODE", vrcitems.ModeActive))
	switch mode {
	case vrcitems.ModeActive, vrcitems.ModeDryRun, vrcitems.ModeDisabled:
	default:
		return AppConfig{}, fmt.Errorf("invalid VRCITEMS_MODE %q (expected active, dry-run, or disabled)", mode)
	}

	shards := 0
	if raw := strings.TrimSpace(os.Getenv("VRCITEMS_SHARDS")); raw != "" {
		shards, err = strconv.Atoi(raw)
		if err != nil || shards < 0 {
			return AppConfig{}, fmt.Errorf("invalid VRCITEMS_SHARDS %q", raw)
		}
	}

	ojtConcurrency := 2
	if raw := strings.TrimSpace(os.Getenv("OPEN_JTALK_MAX_CONCURRENCY")); raw != "" {
		ojtConcurrency, err = strconv.Atoi(raw)
		if err != nil || ojtConcurrency < 1 || ojtConcurrency > 4 {
			return AppConfig{}, fmt.Errorf("invalid OPEN_JTALK_MAX_CONCURRENCY %q (expected 1..4)", raw)
		}
	}

	vvURL := strings.TrimSpace(os.Getenv("VOICEVOX_URL"))
	vvMode := strings.ToLower(strings.TrimSpace(os.Getenv("VOICEVOX_MODE")))
	switch vvMode {
	case "":
		if vvURL == "" {
			vvMode = speech.VoicevoxModeEmbedded
		} else {
			vvMode = speech.VoicevoxModeRemote
		}
	case speech.VoicevoxModeEmbedded, speech.VoicevoxModeRemote:
	default:
		return AppConfig{}, fmt.Errorf("invalid VOICEVOX_MODE %q (expected embedded or remote)", vvMode)
	}

	vvTier := speech.DefaultVoicevoxVVMTier
	vvTierSet := false
	if raw, ok := os.LookupEnv("VOICEVOX_VVM_TIER"); ok {
		vvTierSet = true
		normalized := strings.ToLower(strings.TrimSpace(raw))
		switch normalized {
		case "", "none":
			vvTier = ""
		case "commercial", "full":
			vvTier = normalized
		default:
			return AppConfig{}, fmt.Errorf("invalid VOICEVOX_VVM_TIER %q (expected empty, commercial, or full)", raw)
		}
	}

	vvMaxRSSMB := speech.DefaultVoicevoxMaxRSSMB
	if raw := strings.TrimSpace(os.Getenv("VOICEVOX_MAX_RSS_MB")); raw != "" {
		vvMaxRSSMB, err = strconv.Atoi(raw)
		if err != nil || vvMaxRSSMB <= 0 {
			return AppConfig{}, fmt.Errorf("invalid VOICEVOX_MAX_RSS_MB %q (expected positive integer)", raw)
		}
	}

	vvThreads := speech.DefaultVoicevoxThreads
	if raw := strings.TrimSpace(os.Getenv("VOICEVOX_THREADS")); raw != "" {
		vvThreads, err = strconv.Atoi(raw)
		if err != nil || vvThreads < 1 || vvThreads > 4 {
			return AppConfig{}, fmt.Errorf("invalid VOICEVOX_THREADS %q (expected 1..4)", raw)
		}
	}

	vvMaxConc := speech.DefaultVoicevoxMaxConcurrency
	if raw := strings.TrimSpace(os.Getenv("VOICEVOX_MAX_CONCURRENCY")); raw != "" {
		vvMaxConc, err = strconv.Atoi(raw)
		if err != nil || vvMaxConc < 1 || vvMaxConc > 4 {
			return AppConfig{}, fmt.Errorf("invalid VOICEVOX_MAX_CONCURRENCY %q (expected 1..4)", raw)
		}
	}

	vvIdleTTL, err := parseDurationEnv("VOICEVOX_IDLE_TTL", speech.DefaultVoicevoxIdleTTL)
	if err != nil {
		return AppConfig{}, err
	}
	vvStopGrace, err := parseDurationEnv("VOICEVOX_STOP_GRACE", speech.DefaultVoicevoxStopGrace)
	if err != nil {
		return AppConfig{}, err
	}

	ojtIdleTTL, err := parseDurationEnv("OPEN_JTALK_IDLE_TTL", speech.DefaultOpenJTalkIdleTTL)
	if err != nil {
		return AppConfig{}, err
	}
	ojtStopGrace, err := parseDurationEnv("OPEN_JTALK_STOP_GRACE", speech.DefaultOpenJTalkStopGrace)
	if err != nil {
		return AppConfig{}, err
	}

	chibiIdleTTL, err := parseDurationEnv("CHIBI_IDLE_TTL", speech.DefaultChibiIdleTTL)
	if err != nil {
		return AppConfig{}, err
	}
	chibiStopGrace, err := parseDurationEnv("CHIBI_STOP_GRACE", speech.DefaultChibiStopGrace)
	if err != nil {
		return AppConfig{}, err
	}
	chibiConcurrency := speech.DefaultChibiMaxConc
	if raw := strings.TrimSpace(os.Getenv("CHIBI_MAX_CONCURRENCY")); raw != "" {
		chibiConcurrency, err = strconv.Atoi(raw)
		if err != nil || chibiConcurrency < 1 || chibiConcurrency > 4 {
			return AppConfig{}, fmt.Errorf("invalid CHIBI_MAX_CONCURRENCY %q (expected 1..4)", raw)
		}
	}

	return AppConfig{
		HTTPAddr:               port,
		DataDir:                envOr("DATA_DIR", "./data"),
		PublicBaseURL:          strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/"),
		OIDCAudience:           envOr("OIDC_AUDIENCE", oidc.DefaultAudience),
		OIDCServicesJSON:       strings.TrimSpace(os.Getenv("OIDC_SERVICES_JSON")),
		OIDCServicesFile:       strings.TrimSpace(os.Getenv("OIDC_SERVICES_FILE")),
		TelemetryBearerToken:   strings.TrimSpace(os.Getenv("TELEMETRY_BEARER_TOKEN")),
		OAuthStateSecret:       os.Getenv("OAUTH_STATE_SECRET"),
		OwnerGuildID:           ownerGuildID,
		LiriaToken:             strings.TrimSpace(os.Getenv("LIRIA_DISCORD_TOKEN")),
		LiriaOwnerUserIDs:      ownerUsers,
		VRCItemsToken:          strings.TrimSpace(os.Getenv("VRCITEMS_DISCORD_TOKEN")),
		VRCItemsClientID:       vrcClientID,
		VRCItemsSecret:         strings.TrimSpace(os.Getenv("VRCITEMS_CLIENT_SECRET")),
		VRCItemsMode:           mode,
		VRCItemsSharding:       parseBoolEnv(os.Getenv("VRCITEMS_USE_SHARD_MANAGER")),
		VRCItemsShards:         shards,
		BlockedShops:           parseCSV(os.Getenv("VRCITEMS_BLOCKED_SHOPS")),
		BlockedItems:           parseCSV(os.Getenv("VRCITEMS_BLOCKED_ITEMS")),
		TTSToken:               strings.TrimSpace(os.Getenv("TTS_DISCORD_TOKEN")),
		VoicevoxMode:           vvMode,
		VoicevoxURL:            vvURL,
		VoicevoxAPIKey:         strings.TrimSpace(os.Getenv("VOICEVOX_API_KEY")),
		VoicevoxBin:            envOr("VOICEVOX_BIN", speech.DefaultVoicevoxBin),
		VoicevoxUnixSocket:     strings.TrimSpace(os.Getenv("VOICEVOX_UNIX_SOCKET")),
		VoicevoxModelsDir:      envOr("VOICEVOX_MODELS_DIR", speech.DefaultVoicevoxModelsDir),
		VoicevoxVVMTier:        vvTier,
		VoicevoxVVMTierSet:     vvTierSet,
		VoicevoxLazyCacheDir:   strings.TrimSpace(os.Getenv("VOICEVOX_LAZY_CACHE_DIR")),
		VoicevoxVVMBaseURL:     strings.TrimSpace(os.Getenv("VOICEVOX_VVM_BASE_URL")),
		VoicevoxMaxRSSMB:       vvMaxRSSMB,
		VoicevoxThreads:        vvThreads,
		VoicevoxMaxConcurrency: vvMaxConc,
		VoicevoxIdleTTL:        vvIdleTTL,
		VoicevoxStopGrace:      vvStopGrace,
		OpenJTalkBin:           envOr("OPEN_JTALK_BIN", "open_jtalk"),
		OpenJTalkWorkerBin:     envOr("OPEN_JTALK_WORKER_BIN", speech.DefaultOpenJTalkWorkerBin),
		OpenJTalkUnixSocket:    strings.TrimSpace(os.Getenv("OPEN_JTALK_UNIX_SOCKET")),
		OpenJTalkDicDir:        envOr("OPEN_JTALK_DIC_DIR", "/var/lib/mecab/dic/open-jtalk/naist-jdic"),
		OpenJTalkVoiceDir:      envOr("OPEN_JTALK_VOICE_DIR", "/usr/share/hts-voice"),
		OpenJTalkConcurrency:   ojtConcurrency,
		OpenJTalkIdleTTL:       ojtIdleTTL,
		OpenJTalkStopGrace:     ojtStopGrace,
		ChibiModelsDir:         envOr("CHIBI_MODELS_DIR", speech.DefaultChibiModelsDir),
		ChibiIdleTTL:           chibiIdleTTL,
		ChibiStopGrace:         chibiStopGrace,
		ChibiMaxConcurrency:    chibiConcurrency,
		TTSSingleEngineMode:    parseBoolEnvDefault(os.Getenv("TTS_SINGLE_ENGINE_MODE"), true),
		LogLevel:               parseLogLevel(os.Getenv("LOG_LEVEL")),
	}, nil
}

func loadServiceRegistry(cfg AppConfig) (*services.Registry, error) {
	if cfg.OIDCServicesFile != "" {
		raw, err := os.ReadFile(cfg.OIDCServicesFile)
		if err != nil {
			return nil, fmt.Errorf("read OIDC_SERVICES_FILE %s: %w", cfg.OIDCServicesFile, err)
		}
		return services.LoadFromJSON(raw)
	}
	return services.LoadFromJSON([]byte(cfg.OIDCServicesJSON))
}

// TTSConfig builds the structured tts.Config from AppConfig.
func (c AppConfig) TTSConfig() tts.Config {
	return tts.Config{
		Token:        c.TTSToken,
		OwnerGuildID: c.OwnerGuildID,
		Voicevox: tts.VoicevoxConfig{
			Mode:           c.VoicevoxMode,
			URL:            c.VoicevoxURL,
			APIKey:         c.VoicevoxAPIKey,
			Bin:            c.VoicevoxBin,
			UnixSocket:     c.VoicevoxUnixSocket,
			ModelsDir:      c.VoicevoxModelsDir,
			VVMTier:        c.VoicevoxVVMTier,
			VVMTierSet:     c.VoicevoxVVMTierSet,
			LazyCacheDir:   c.VoicevoxLazyCacheDir,
			VVMBaseURL:     c.VoicevoxVVMBaseURL,
			MaxRSSMB:       c.VoicevoxMaxRSSMB,
			Threads:        c.VoicevoxThreads,
			MaxConcurrency: c.VoicevoxMaxConcurrency,
			IdleTTL:        c.VoicevoxIdleTTL,
			StopGrace:      c.VoicevoxStopGrace,
		},
		OpenJTalk: tts.OpenJTalkConfig{
			Bin:            c.OpenJTalkBin,
			WorkerBin:      c.OpenJTalkWorkerBin,
			UnixSocket:     c.OpenJTalkUnixSocket,
			DicDir:         c.OpenJTalkDicDir,
			VoiceDir:       c.OpenJTalkVoiceDir,
			MaxConcurrency: c.OpenJTalkConcurrency,
			IdleTTL:        c.OpenJTalkIdleTTL,
			StopGrace:      c.OpenJTalkStopGrace,
		},
		Chibi: tts.ChibiConfig{
			ModelsDir:      c.ChibiModelsDir,
			IdleTTL:        c.ChibiIdleTTL,
			StopGrace:      c.ChibiStopGrace,
			MaxConcurrency: c.ChibiMaxConcurrency,
		},
		Residency: tts.ResidencyConfig{
			SingleEngineMode: c.TTSSingleEngineMode,
		},
		LogLevel: c.LogLevel,
	}
}

func envOr(key, def string) string {
	return cmp.Or(strings.TrimSpace(os.Getenv(key)), def)
}

func parseCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseSnowflakeList(raw string) ([]snowflake.ID, error) {
	parts := parseCSV(raw)
	out := make([]snowflake.ID, 0, len(parts))
	for _, p := range parts {
		id, err := snowflake.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("invalid snowflake %q: %w", p, err)
		}
		out = append(out, id)
	}
	return out, nil
}

func parseBoolEnv(raw string) bool {
	return parseBoolEnvDefault(raw, false)
}

func parseBoolEnvDefault(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func parseDurationEnv(key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	var d time.Duration
	if secs, err := strconv.Atoi(raw); err == nil {
		d = time.Duration(secs) * time.Second
	} else {
		var parseErr error
		d, parseErr = time.ParseDuration(raw)
		if parseErr != nil {
			return 0, fmt.Errorf("invalid %s %q: %w", key, raw, parseErr)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be positive", key, raw)
	}
	return d, nil
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
