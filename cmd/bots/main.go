package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/liria24/bots/internal/bots/liria"
	"github.com/liria24/bots/internal/bots/tts"
	vrcitemsbot "github.com/liria24/bots/internal/bots/vrcitems"
	"github.com/liria24/bots/internal/platform"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/httpserver"
	"github.com/liria24/bots/internal/platform/oidc"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/vrcitems"
	"github.com/liria24/bots/internal/vrcitems/sources/booth"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "import-booth-kv" {
		if err := runImportBoothKV(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "import-booth-kv error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "smoke-tts" {
		if err := runSmokeTTS(); err != nil {
			fmt.Fprintf(os.Stderr, "smoke-tts error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := runServer(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func runServer() error {
	cfg, err := LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Initialize separated SQLite databases (bots.db + tts_cache.db) and run startup migrations
	// AFTER Railway Volume is mounted (never in preDeploy).
	st, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := st.Close(cCtx); err != nil {
			logger.Error("store close / wal_checkpoint failed", slog.Any("err", err))
		} else {
			logger.Info("sqlite store checkpointed and closed")
		}
	}()

	registry, err := loadServiceRegistry(cfg)
	if err != nil {
		return fmt.Errorf("load service registry: %w", err)
	}

	verifier := oidc.NewVerifier(registry, cfg.OIDCAudience, oidc.WithLogger(logger))
	// Each Discord bot maintains its own Authorizer because SyncApplication(app)
	// overwrites the synced owner set for that bot's application.
	az := authz.NewAuthorizer(st, cfg.LiriaOwnerUserIDs, nil)
	vrcAz := authz.NewAuthorizer(st, cfg.LiriaOwnerUserIDs, nil)
	ttsAz := authz.NewAuthorizer(st, cfg.LiriaOwnerUserIDs, nil)

	liriaBot := liria.NewBot(cfg.LiriaToken, st, registry, az, logger)

	redirectURI := ""
	if cfg.PublicBaseURL != "" {
		redirectURI = cfg.PublicBaseURL + "/oauth/vrc-items/callback"
	}
	vrcSources := vrcitems.NewSourceRegistry(booth.NewSource())
	onboarding := vrcitems.NewOnboardingManager(
		st,
		cfg.VRCItemsClientID,
		cfg.VRCItemsSecret,
		redirectURI,
		cfg.OAuthStateSecret,
		logger,
		vrcitems.WithSourceRegistry(vrcSources),
	)

	alertHook := vrcitemsbot.NewAlertFunc(liriaBot.Dispatcher(), logger)

	vrcBot := vrcitemsbot.NewBot(vrcitemsbot.Config{
		Token:              cfg.VRCItemsToken,
		Mode:               cfg.VRCItemsMode,
		UseShardManager:    cfg.VRCItemsSharding,
		ShardCount:         cfg.VRCItemsShards,
		StaticBlockedShops: cfg.BlockedShops,
		StaticBlockedItems: cfg.BlockedItems,
		SourceRegistry:     vrcSources,
	}, st, vrcAz, onboarding, alertHook, logger)

	ttsBot := tts.NewBot(cfg.TTSConfig(), st, ttsAz, logger)

	var sup *platform.Supervisor
	httpMod := httpserver.NewServer(
		httpserver.Config{
			Addr:                 cfg.HTTPAddr,
			PublicBaseURL:        cfg.PublicBaseURL,
			TelemetryBearerToken: cfg.TelemetryBearerToken,
		},
		verifier,
		az,
		liriaBot.Dispatcher(),
		onboarding,
		func() map[string]bool {
			if sup == nil {
				return map[string]bool{}
			}
			return sup.HealthSnapshot()
		},
		logger,
	)
	httpMod.SetTelemetryProvider(func(ctx context.Context) (any, error) {
		return ttsBot.TelemetrySnapshot(ctx)
	})

	sup = platform.NewSupervisor(
		logger,
		[]platform.Module{liriaBot, vrcBot, ttsBot, httpMod},
		platform.WithShutdownTimeout(25*time.Second),
	)

	logger.Info("starting liria24/bots consolidated runtime",
		slog.String("http_addr", cfg.HTTPAddr),
		slog.String("data_dir", cfg.DataDir),
		slog.String("vrcitems_mode", cfg.VRCItemsMode),
	)
	return sup.Run(ctx)
}
