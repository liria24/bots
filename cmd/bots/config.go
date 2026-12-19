package main

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/oidc"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/vrcitems"
)

type AppConfig struct {
	HTTPAddr          string
	DataDir           string
	PublicBaseURL     string
	OIDCAudience      string
	OIDCServicesJSON  string
	OIDCServicesFile  string
	OAuthStateSecret  string
	AllowedGuildIDs   []snowflake.ID
	LiriaToken        string
	LiriaOwnerUserIDs []snowflake.ID
	VRCItemsToken     string
	VRCItemsClientID  snowflake.ID
	VRCItemsSecret    string
	VRCItemsMode      string
	VRCItemsSharding  bool
	VRCItemsShards    int
	BlockedShops      []string
	BlockedItems      []string
	TTSToken             string
	VoicevoxURL          string
	VoicevoxAPIKey       string
	OpenJTalkBin         string
	OpenJTalkDicDir      string
	OpenJTalkVoiceDir    string
	OpenJTalkConcurrency int
	LogLevel             slog.Level
}

func LoadConfig() (AppConfig, error) {
	port := envOr("PORT", "8080")
	if !strings.Contains(port, ":") {
		port = ":" + port
	}

	allowedGuilds, err := parseSnowflakeList(os.Getenv("ALLOWED_GUILD_IDS"))
	if err != nil {
		return AppConfig{}, fmt.Errorf("ALLOWED_GUILD_IDS: %w", err)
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

	return AppConfig{
		HTTPAddr:             port,
		DataDir:              envOr("DATA_DIR", "./data"),
		PublicBaseURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/"),
		OIDCAudience:         envOr("OIDC_AUDIENCE", oidc.DefaultAudience),
		OIDCServicesJSON:     strings.TrimSpace(os.Getenv("OIDC_SERVICES_JSON")),
		OIDCServicesFile:     strings.TrimSpace(os.Getenv("OIDC_SERVICES_FILE")),
		OAuthStateSecret:     os.Getenv("OAUTH_STATE_SECRET"),
		AllowedGuildIDs:      allowedGuilds,
		LiriaToken:           strings.TrimSpace(os.Getenv("LIRIA_DISCORD_TOKEN")),
		LiriaOwnerUserIDs:    ownerUsers,
		VRCItemsToken:        strings.TrimSpace(os.Getenv("VRCITEMS_DISCORD_TOKEN")),
		VRCItemsClientID:     vrcClientID,
		VRCItemsSecret:       strings.TrimSpace(os.Getenv("VRCITEMS_CLIENT_SECRET")),
		VRCItemsMode:         mode,
		VRCItemsSharding:     parseBoolEnv(os.Getenv("VRCITEMS_USE_SHARD_MANAGER")),
		VRCItemsShards:       shards,
		BlockedShops:         parseCSV(os.Getenv("VRCITEMS_BLOCKED_SHOPS")),
		BlockedItems:         parseCSV(os.Getenv("VRCITEMS_BLOCKED_ITEMS")),
		TTSToken:             strings.TrimSpace(os.Getenv("TTS_DISCORD_TOKEN")),
		VoicevoxURL:          envOr("VOICEVOX_URL", "http://voicevox.railway.internal:50021"),
		VoicevoxAPIKey:       strings.TrimSpace(os.Getenv("VOICEVOX_API_KEY")),
		OpenJTalkBin:         envOr("OPEN_JTALK_BIN", "open_jtalk"),
		OpenJTalkDicDir:      envOr("OPEN_JTALK_DIC_DIR", "/var/lib/mecab/dic/open-jtalk/naist-jdic"),
		OpenJTalkVoiceDir:    envOr("OPEN_JTALK_VOICE_DIR", "/usr/share/hts-voice"),
		OpenJTalkConcurrency: ojtConcurrency,
		LogLevel:             parseLogLevel(os.Getenv("LOG_LEVEL")),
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

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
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
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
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
