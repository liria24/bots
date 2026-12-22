package tts

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/discordx"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const (
	defaultStatusMessage = "Let me in with /join"
	prewarmCallTimeout   = 60 * time.Second
	autoReconnectMaxAgeS = 120
)

// VoicevoxConfig configures embedded or remote voicevox-go integration.
type VoicevoxConfig struct {
	Mode         string
	URL          string
	APIKey       string
	Bin          string
	UnixSocket   string
	ModelsDir    string
	VVMTier      string
	VVMTierSet   bool
	LazyCacheDir string
	VVMBaseURL   string
	MaxRSSMB     int
	IdleTTL      time.Duration
	StopGrace    time.Duration
}

// OpenJTalkConfig configures the local Open JTalk worker integration.
type OpenJTalkConfig struct {
	Bin            string
	WorkerBin      string
	UnixSocket     string
	DicDir         string
	VoiceDir       string
	MaxConcurrency int
	IdleTTL        time.Duration
	StopGrace      time.Duration
}

// ChibiConfig configures lazy-loaded Chibi-TTS integration.
type ChibiConfig struct {
	ModelsDir      string
	IdleTTL        time.Duration
	StopGrace      time.Duration
	MaxConcurrency int
}

// ResidencyConfig configures single-engine mutual exclusion behavior.
type ResidencyConfig struct {
	SingleEngineMode     bool
	SingleEngineCooldown time.Duration
}

// Config configures the private TTS bot module (`tts`).
type Config struct {
	Token        string
	OwnerGuildID snowflake.ID
	Voicevox     VoicevoxConfig
	OpenJTalk    OpenJTalkConfig
	Chibi        ChibiConfig
	Residency    ResidencyConfig
	LogLevel     slog.Level
}

// Bot implements the private owner VC reader module (`tts`) supporting built-in Open JTalk,
// lazy-loaded Chibi-TTS, and embedded on-demand (or remote) voicevox-go with smart prewarming and unload.
type Bot struct {
	cfg           Config
	store         *store.Store
	authz         *authz.Authorizer
	emojis        *appemoji.Registry
	catalog       *speech.SpeakerCatalog
	prewarm       *speech.PrewarmTracker
	vvSupervisor  *speech.VoicevoxSupervisor
	wakeup        *speech.WakeupGate
	voicevox      *speech.VoicevoxClient
	chibi         *speech.ChibiProvider
	openjtalk     *speech.OpenJTalkProvider
	residency     *speech.ResidencyController
	telemetry     *speech.TelemetryCollector
	router        *speech.Router
	dictCache     *speech.DictCache
	settingsCache *ttsSettingsCache
	pipeline      *speech.Pipeline
	logger        *slog.Logger
	nowFn         func() time.Time

	mu              sync.Mutex
	client          *bot.Client
	telCancel       context.CancelFunc
	telDone         chan struct{}
	healthy         atomic.Bool
	prewarmCoord    *prewarmCoordinator
	componentRouter *discordx.ComponentRouter
}

// NewBot creates a new TTS Bot module wired with Open JTalk, embedded/remote voicevox-go,
// smart prewarm/unload, guild dictionary caching, and bounded audio caching.
func NewBot(cfg Config, st *store.Store, az *authz.Authorizer, logger *slog.Logger) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	l := logger.With(slog.String("module", "tts"))
	var (
		audioStore  store.AudioCacheStore
		configStore store.TTSConfigStore
		telStore    store.TelemetryStore
	)
	if st != nil {
		audioStore = st
		configStore = st
		telStore = st
	}
	catalog := speech.NewSpeakerCatalog(configStore, l)
	prewarm := speech.NewPrewarmTracker(speech.DefaultPrewarmCooldown)

	mode := strings.ToLower(strings.TrimSpace(cfg.Voicevox.Mode))
	if mode == "" {
		if strings.TrimSpace(cfg.Voicevox.URL) == "" {
			mode = speech.VoicevoxModeEmbedded
		} else {
			mode = speech.VoicevoxModeRemote
		}
	}

	cooldown := cfg.Residency.SingleEngineCooldown
	if cooldown <= 0 {
		cooldown = speech.DefaultSingleEngineCooldown
	}

	var (
		vvSup  *speech.VoicevoxSupervisor
		wakeup *speech.WakeupGate
		vv     *speech.VoicevoxClient
		chibi  *speech.ChibiProvider
	)
	residency := speech.NewResidencyController(speech.ResidencyControllerConfig{
		BaseMaxRSSMB: cfg.Voicevox.MaxRSSMB,
		ApplyPolicy: func(ctx context.Context, policy speech.VoicevoxPoolPolicy) error {
			if vv == nil {
				return nil
			}
			return vv.UpdatePoolPolicy(ctx, policy)
		},
		Logger: l,
	})
	arbiter := speech.NewEngineArbiter(residency, cooldown)
	vvOpts := []speech.VoicevoxOption{
		speech.WithVoicevoxAPIKey(cfg.Voicevox.APIKey),
		speech.WithSpeakerCatalog(catalog),
		speech.WithPrewarmTracker(prewarm),
		speech.WithVoicevoxOnModelUsed(residency.RecordVoicevoxModel),
	}
	if cfg.Residency.SingleEngineMode {
		vvOpts = append(vvOpts, speech.WithVoicevoxBeforeLoad(func(ctx context.Context) {
			arbiter.BeforeLoad(ctx, speech.ProviderVoicevox)
		}))
	}
	if mode == speech.VoicevoxModeEmbedded {
		vvSup = speech.NewVoicevoxSupervisor(speech.VoicevoxSupervisorConfig{
			BinaryPath:      cfg.Voicevox.Bin,
			SocketPath:      cfg.Voicevox.UnixSocket,
			ModelsDir:       cfg.Voicevox.ModelsDir,
			OpenJTalkDicDir: cfg.OpenJTalk.DicDir,
			VVMTier:         cfg.Voicevox.VVMTier,
			VVMTierSet:      cfg.Voicevox.VVMTierSet,
			LazyCacheDir:    cfg.Voicevox.LazyCacheDir,
			MaxRSSMB:        cfg.Voicevox.MaxRSSMB,
			VVMBaseURL:      cfg.Voicevox.VVMBaseURL,
			IdleTTL:         cfg.Voicevox.IdleTTL,
			StopGrace:       cfg.Voicevox.StopGrace,
			LogLevel:        cfg.LogLevel,
			OnExit:          prewarm.Reset,
			OnReady: func(ctx context.Context) {
				if err := residency.ApplyCurrentPolicy(ctx); err != nil {
					l.Debug("failed to apply initial residency policy to voicevox-go", slog.Any("err", err))
				}
			},
		}, l)
		vvOpts = append(vvOpts, speech.WithVoicevoxSupervisor(vvSup))
		vv = speech.NewVoicevoxClient("", nil, audioStore, l, vvOpts...)
	} else {
		wakeup = speech.NewWakeupGate(cfg.Voicevox.URL, l)
		vv = speech.NewVoicevoxClient(cfg.Voicevox.URL, wakeup, audioStore, l, vvOpts...)
	}

	sharedEnc := speech.NewOpusEncoder()
	ojt := speech.NewOpenJTalkProvider(speech.OpenJTalkConfig{
		BinaryPath:     cfg.OpenJTalk.Bin,
		WorkerBin:      cfg.OpenJTalk.WorkerBin,
		SocketPath:     cfg.OpenJTalk.UnixSocket,
		DicDir:         cfg.OpenJTalk.DicDir,
		VoiceDir:       cfg.OpenJTalk.VoiceDir,
		MaxConcurrency: cfg.OpenJTalk.MaxConcurrency,
		IdleTTL:        cfg.OpenJTalk.IdleTTL,
		StopGrace:      cfg.OpenJTalk.StopGrace,
		LogLevel:       cfg.LogLevel,
		OpusEncoder:    sharedEnc,
	}, l)
	chibiCfg := speech.ChibiConfig{
		ModelsDir:      cfg.Chibi.ModelsDir,
		IdleTTL:        cfg.Chibi.IdleTTL,
		StopGrace:      cfg.Chibi.StopGrace,
		MaxConcurrency: cfg.Chibi.MaxConcurrency,
		OpusEncoder:    sharedEnc,
	}
	if cfg.Residency.SingleEngineMode {
		chibiCfg.BeforeLoad = func(ctx context.Context) {
			arbiter.BeforeLoad(ctx, speech.ProviderChibi)
		}
	}
	chibi = speech.NewChibiProvider(chibiCfg, l)
	arbiter.Register(chibi, vv)
	var vvMetrics, ojtMetrics speech.ProcessMetricsSource
	if vvSup != nil {
		vvMetrics = vvSup
	}
	if ojtSup := ojt.Supervisor(); ojtSup != nil {
		ojtMetrics = ojtSup
	}
	telemetry := speech.NewTelemetryCollector(speech.TelemetryCollectorConfig{
		Store:            telStore,
		Residency:        residency,
		VoicevoxMetrics:  vvMetrics,
		OpenJTalkMetrics: ojtMetrics,
		Logger:           l,
	})
	router := speech.NewRouter(audioStore, l, []speech.RouterOption{speech.WithRouterTelemetry(telemetry)}, ojt, chibi, vv)
	dictCache := speech.NewDictCache(configStore, l)
	pipeline := speech.NewPipeline(router, l)

	b := &Bot{
		cfg:           cfg,
		store:         st,
		authz:         az,
		emojis:        appemoji.NewRegistry(l),
		catalog:       catalog,
		prewarm:       prewarm,
		vvSupervisor:  vvSup,
		wakeup:        wakeup,
		voicevox:      vv,
		chibi:         chibi,
		openjtalk:     ojt,
		residency:     residency,
		telemetry:     telemetry,
		router:        router,
		dictCache:     dictCache,
		settingsCache: newTTSSettingsCache(),
		pipeline:      pipeline,
		logger:        l,
		nowFn:         time.Now,
	}
	b.prewarmCoord = newPrewarmCoordinator(pipeline, prewarm, vv, chibi, l, func() time.Time { return b.nowFn() })
	b.componentRouter = b.newComponentRouter()

	idleManaged := []speech.IdleManagedProvider{ojt, chibi, vv}
	pipeline.SetOnSessionJoined(func(_ snowflake.ID) {
		for _, p := range idleManaged {
			p.CancelIdleStop()
		}
		active := pipeline.ActiveSessionCount()
		residency.OnSessionsChanged(active)
		telemetry.ObserveActiveVCs(active)
	})
	pipeline.SetOnAllSessionsClosed(func(ctx context.Context) {
		b.cancelAllPrewarms()
		residency.OnSessionsChanged(0)
		telemetry.ObserveActiveVCs(0)
		for _, p := range idleManaged {
			p.ScheduleIdleStop(ctx)
		}
	})
	pipeline.SetOnSessionLeft(func(guildID snowflake.ID) {
		b.cancelGuildPrewarms(guildID)
		active := pipeline.ActiveSessionCount()
		residency.OnSessionsChanged(active)
		telemetry.ObserveActiveVCs(active)
		if b.store == nil {
			return
		}
		dCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := b.store.DeleteTTSActiveSession(dCtx, guildID.String()); err != nil {
			b.logger.Warn("failed to delete tts active session", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		}
	})

	return b
}

// Catalog returns the speaker catalog managed by this Bot.
func (b *Bot) Catalog() *speech.SpeakerCatalog { return b.catalog }

// Router returns the multi-provider speech Router managed by this Bot.
func (b *Bot) Router() *speech.Router { return b.router }

// Pipeline returns the voice playback Pipeline managed by this Bot.
func (b *Bot) Pipeline() *speech.Pipeline { return b.pipeline }

// VoicevoxSupervisor returns the embedded voicevox-go supervisor (nil in remote mode).
func (b *Bot) VoicevoxSupervisor() *speech.VoicevoxSupervisor { return b.vvSupervisor }

// Chibi returns the lazy-loaded Chibi-TTS provider managed by this Bot.
func (b *Bot) Chibi() *speech.ChibiProvider { return b.chibi }

// OpenJTalk returns the local Open JTalk provider managed by this Bot.
func (b *Bot) OpenJTalk() *speech.OpenJTalkProvider { return b.openjtalk }

// Residency returns the dynamic RAM ResidencyController managed by this Bot.
func (b *Bot) Residency() *speech.ResidencyController { return b.residency }

func (b *Bot) isOwner(userID snowflake.ID) bool {
	return b.authz != nil && b.authz.IsOwner(userID)
}

// TelemetrySnapshot returns sleep-safe live runtime metrics plus 24h/7d SQLite rollups.
func (b *Bot) TelemetrySnapshot(ctx context.Context) (speech.TelemetryResponse, error) {
	return b.telemetry.Snapshot(ctx)
}

// SampleAndTelemetrySnapshot samples already-running processes without waking sleeping workers
// and returns the refreshed telemetry snapshot.
func (b *Bot) SampleAndTelemetrySnapshot(ctx context.Context) (speech.TelemetryResponse, error) {
	b.telemetry.SampleOnce(ctx)
	return b.telemetry.Snapshot(ctx)
}

// SyncEmbeddedCatalogOnStartup runs `voicevox-go --dump-speakers` (zero ONNX RAM) only when
// the catalog is empty or the (vvm_tier, binary fingerprint) changed since the last sync.
func (b *Bot) SyncEmbeddedCatalogOnStartup(ctx context.Context) error {
	if b.vvSupervisor == nil {
		return nil
	}
	fp, err := b.vvSupervisor.BinaryFingerprint()
	if err != nil {
		return err
	}
	tier := b.vvSupervisor.ResolvedVVMTier()

	needSync := !b.catalog.IsSynced()
	if !needSync && b.store != nil {
		meta, err := b.store.GetTTSCatalogMeta(ctx)
		if err != nil {
			needSync = true
		} else if meta == nil || meta.VVMTier != tier || meta.BinFingerprint != fp {
			needSync = true
		}
	}
	if !needSync {
		return nil
	}

	styles, err := b.vvSupervisor.DumpSpeakers(ctx)
	if err != nil {
		return err
	}
	if len(styles) == 0 {
		return nil
	}
	now := b.nowFn().UTC()
	meta := store.TTSCatalogMeta{
		VVMTier:        tier,
		BinFingerprint: fp,
		SyncedAt:       now,
	}
	if err := b.catalog.UpdateFromSpeakersWithMeta(ctx, styles, meta); err != nil {
		return err
	}
	b.logger.Info("synced embedded voicevox speaker catalog",
		slog.String("vvm_tier", tier),
		slog.Int("styles", len(styles)),
	)
	return nil
}

// Name returns the supervisor module name.
func (b *Bot) Name() string { return "tts" }

// ShutdownPriority places tts voice session teardown in the workers phase.
func (b *Bot) ShutdownPriority() int { return platform.ShutdownPriorityWorkers }

// Healthy reports whether the tts module is active.
func (b *Bot) Healthy() bool { return b.healthy.Load() }

// Start connects the tts Discord client with DAVE E2EE support (`golibdave.NewSession` when built with CGO).
func (b *Bot) Start(ctx context.Context) error {
	if b.vvSupervisor != nil {
		syncCtx, syncCancel := context.WithTimeout(ctx, 15*time.Second)
		if err := b.SyncEmbeddedCatalogOnStartup(syncCtx); err != nil {
			b.logger.Warn("embedded voicevox startup catalog sync failed", slog.Any("err", err))
		}
		syncCancel()
	}

	telCtx, telCancel := context.WithCancel(ctx)
	telDone := make(chan struct{})
	b.mu.Lock()
	b.telCancel = telCancel
	b.telDone = telDone
	b.mu.Unlock()
	go func() {
		defer close(telDone)
		b.telemetry.Run(telCtx)
	}()
	defer func() {
		telCancel()
		<-telDone
	}()

	if b.cfg.Token == "" {
		b.logger.Warn("TTS_DISCORD_TOKEN not set; tts Discord client disabled")
		b.healthy.Store(true)
		defer b.healthy.Store(false)
		<-ctx.Done()
		return nil
	}

	client, err := disgo.New(
		b.cfg.Token,
		bot.WithGatewayConfigOpts(
			gateway.WithCompression(gateway.CompressionZlibPayload),
			gateway.WithIntents(
				gateway.IntentGuilds,
				gateway.IntentGuildVoiceStates,
				gateway.IntentGuildMessages,
				gateway.IntentGuildMessageTyping,
				gateway.IntentMessageContent,
			),
			gateway.WithPresenceOpts(
				gateway.WithCustomActivity(defaultStatusMessage),
				gateway.WithOnlineStatus(discord.OnlineStatusOnline),
			),
		),
		bot.WithCacheConfigOpts(
			cache.WithCaches(
				cache.FlagGuilds,
				cache.FlagChannels,
				cache.FlagVoiceStates,
			),
			cache.WithMemberCache(newBotFlagMemberCache()),
		),
		bot.WithVoiceManagerConfigOpts(
			voice.WithDaveSessionCreateFunc(newDaveSessionCreateFunc(b.logger)),
			voice.WithConnCreateFunc(speech.NewRecoveringConnCreateFunc(b.pipeline)),
		),
		bot.WithEventManagerConfigOpts(
			bot.WithAsyncEventsEnabled(),
		),
		bot.WithEventListenerFunc(b.onReady),
		bot.WithEventListenerFunc(b.onGuildReady),
		bot.WithEventListenerFunc(b.handleCommand),
		bot.WithEventListenerFunc(b.handleComponent),
		bot.WithEventListenerFunc(b.handleModalSubmit),
		bot.WithEventListenerFunc(b.onAutocomplete),
		bot.WithEventListenerFunc(b.onGuildVoiceStateUpdate),
		bot.WithEventListenerFunc(b.onVoiceServerUpdate),
		bot.WithEventListenerFunc(b.onGuildMessageCreate),
		bot.WithEventListenerFunc(b.onGuildMemberTypingStart),
	)
	if err != nil {
		return fmt.Errorf("tts disgo.New: %w", err)
	}

	b.mu.Lock()
	b.client = client
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		shouldClose := b.client == client
		if shouldClose {
			b.client = nil
		}
		b.mu.Unlock()
		if shouldClose {
			cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
			client.Close(cCtx)
			cCancel()
		}
	}()

	app, err := client.Rest.GetCurrentApplication(rest.WithCtx(ctx))
	if err != nil {
		return fmt.Errorf("tts GetCurrentApplication: %w", err)
	}
	b.authz.SyncApplication(app)
	emojiCtx, emojiCancel := context.WithTimeout(ctx, 10*time.Second)
	_ = b.emojis.Sync(emojiCtx, client.Rest, app.ID, appemoji.TTSSpecs())
	emojiCancel()
	b.pipeline.SetVoiceManager(client.VoiceManager, app.ID)
	b.pipeline.SetInspector(disgoVoiceInspector{client: client})

	includeGlobalTelemetry := b.cfg.OwnerGuildID == 0
	if _, err := client.Rest.SetGlobalCommands(app.ID, buildSlashCommands(includeGlobalTelemetry), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("tts SetGlobalCommands: %w", err)
	}
	if b.cfg.OwnerGuildID != 0 {
		if _, err := client.Rest.SetGuildCommands(app.ID, b.cfg.OwnerGuildID, buildOwnerSlashCommands(), rest.WithCtx(ctx)); err != nil {
			b.logger.Error("failed to register owner guild slash commands",
				slog.String("owner_guild_id", b.cfg.OwnerGuildID.String()),
				slog.Any("err", err),
			)
		}
	}

	if err := client.OpenGateway(ctx); err != nil {
		return fmt.Errorf("tts OpenGateway: %w", err)
	}

	b.healthy.Store(true)
	defer b.healthy.Store(false)

	<-ctx.Done()
	return nil
}

// Shutdown persists active VC sessions, disconnects all voice connections (without firing
// onAllSessionsClosed or deleting saved sessions), stops the embedded voicevox-go subprocess,
// and closes the Discord gateway client in strict serial order.
func (b *Bot) Shutdown(ctx context.Context) error {
	b.healthy.Store(false)

	if b.store != nil {
		snaps := b.pipeline.ActiveSessions()
		now := b.nowFn().UTC()
		rows := make([]store.TTSActiveSession, 0, len(snaps))
		for _, snap := range snaps {
			rows = append(rows, store.TTSActiveSession{
				GuildID:        snap.GuildID.String(),
				VoiceChannelID: snap.VoiceChannelID.String(),
				TextChannelID:  snap.TextChannelID.String(),
				SavedAt:        now,
			})
		}
		if err := b.store.SaveTTSActiveSessions(ctx, rows); err != nil {
			b.logger.Warn("failed to persist active tts sessions on shutdown", slog.Any("err", err))
		}
	}

	b.pipeline.Shutdown(ctx)
	b.cancelAllPrewarms()
	b.mu.Lock()
	telCancel := b.telCancel
	telDone := b.telDone
	b.telCancel = nil
	b.telDone = nil
	b.mu.Unlock()
	if telCancel != nil {
		telCancel()
	}
	if telDone != nil {
		select {
		case <-telDone:
		case <-ctx.Done():
		}
	}
	if err := b.telemetry.FlushWindow(ctx); err != nil {
		b.logger.Warn("tts telemetry flush on shutdown failed", slog.Any("err", err))
	}
	b.residency.Close()
	b.router.Shutdown(ctx)
	// Close Chibi before Open JTalk so Chibi stops borrowing the shared OpusEncoder pool before disposal.
	_ = b.chibi.Close()
	if err := b.openjtalk.Shutdown(ctx); err != nil {
		b.logger.Warn("openjtalk shutdown incomplete", slog.Any("err", err))
	}

	if b.vvSupervisor != nil {
		if err := b.vvSupervisor.Shutdown(ctx); err != nil {
			b.logger.Warn("voicevox supervisor shutdown incomplete", slog.Any("err", err))
		}
	} else if b.voicevox != nil {
		if err := b.voicevox.UnloadAll(ctx); err != nil {
			b.logger.Debug("voicevox /v1/unload failed on shutdown", slog.Any("err", err))
		}
	}

	b.mu.Lock()
	client := b.client
	b.client = nil
	b.mu.Unlock()
	if client != nil {
		client.Close(ctx)
	}
	return nil
}

func (b *Bot) onReady(e *events.Ready) {
	b.logger.Info("tts logged in", slog.String("user", e.User.Tag()))
	b.pipeline.SetVoiceManager(e.Client().VoiceManager, e.User.ID)

	client := e.Client()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if app, err := client.Rest.GetCurrentApplication(rest.WithCtx(ctx)); err == nil {
			b.authz.SyncApplication(app)
		}
	}()
}

func (b *Bot) onGuildReady(e *events.GuildReady) {
	if e.Guild.ID == 0 {
		return
	}
	client := e.Client()
	guildID := e.Guild.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = b.autoReconnectGuild(ctx, guildID, disgoVoiceInspector{client: client}, func(vcID snowflake.ID) map[snowflake.ID]struct{} {
			members := make(map[snowflake.ID]struct{})
			for vs := range client.Caches.VoiceStates(guildID) {
				if vs.ChannelID == nil || *vs.ChannelID != vcID || vs.UserID == client.ID() {
					continue
				}
				if m, ok := client.Caches.Member(guildID, vs.UserID); ok && m.User.Bot {
					continue
				}
				members[vs.UserID] = struct{}{}
			}
			return members
		})
	}()
}

func (b *Bot) autoReconnectGuild(
	ctx context.Context,
	guildID snowflake.ID,
	inspector speech.VoiceChannelInspector,
	initialMembers func(vcID snowflake.ID) map[snowflake.ID]struct{},
) (bool, error) {
	if b.store == nil {
		return false, nil
	}
	saved, err := b.store.PopTTSActiveSession(ctx, guildID.String())
	if err != nil {
		b.logger.Warn("failed to pop saved tts session", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return false, err
	}
	if saved == nil {
		return false, nil
	}
	if b.nowFn().UTC().Unix()-saved.SavedAt.Unix() > autoReconnectMaxAgeS {
		b.logger.Info("skipping stale saved tts session",
			slog.String("guild_id", guildID.String()),
			slog.Time("saved_at", saved.SavedAt),
		)
		return false, nil
	}

	vcID, err := snowflake.Parse(saved.VoiceChannelID)
	if err != nil || vcID == 0 {
		return false, fmt.Errorf("invalid saved voice_channel_id %q", saved.VoiceChannelID)
	}
	tcID, err := snowflake.Parse(saved.TextChannelID)
	if err != nil || tcID == 0 {
		return false, fmt.Errorf("invalid saved text_channel_id %q", saved.TextChannelID)
	}
	if inspector != nil && inspector.IsStageChannel(vcID) {
		return false, nil
	}

	var members map[snowflake.ID]struct{}
	if initialMembers != nil {
		members = initialMembers(vcID)
	}
	if len(members) == 0 {
		b.logger.Info("skipping auto-reconnect; no non-bot members in VC",
			slog.String("guild_id", guildID.String()),
			slog.String("voice_channel_id", vcID.String()),
		)
		return false, nil
	}

	joined, err := b.pipeline.JoinIfNotConnected(context.Background(), guildID, vcID, tcID, members, func(openErr error) {
		if openErr != nil {
			b.logger.Error("auto-reconnect voice open failed", slog.String("guild_id", guildID.String()), slog.Any("err", openErr))
		}
	})
	if err != nil {
		b.logger.Warn("auto-reconnect join failed", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return false, err
	}
	if !joined {
		return false, nil
	}
	if cfg, err := b.store.GetTTSGuildSettings(ctx, guildID.String()); err == nil {
		b.pipeline.SetAutoReadVCChat(guildID, cfg.AutoReadTextInVoice)
	} else {
		b.pipeline.SetAutoReadVCChat(guildID, false)
	}
	b.logger.Info("auto-reconnected tts session after restart",
		slog.String("guild_id", guildID.String()),
		slog.String("voice_channel_id", vcID.String()),
		slog.String("text_channel_id", tcID.String()),
	)
	return true, nil
}

func (b *Bot) onGuildVoiceStateUpdate(e *events.GuildVoiceStateUpdate) {
	if e.VoiceState.GuildID == 0 {
		return
	}
	b.pipeline.HandleVoiceStateUpdate(e.VoiceState, e.Member.User.Bot)
}

func (b *Bot) onVoiceServerUpdate(e *events.VoiceServerUpdate) {
	if e.GuildID == 0 {
		return
	}
	b.pipeline.HandleVoiceServerUpdate(e.GuildID, e.Endpoint, e.Token)
}

func shouldIgnoreTTSMessage(raw string) bool {
	content := strings.TrimSpace(raw)
	if content == "" {
		return true
	}
	return strings.HasPrefix(content, "/") || strings.HasPrefix(content, ";") || strings.HasPrefix(content, "；")
}

func (b *Bot) onGuildMessageCreate(e *events.GuildMessageCreate) {
	b.handleIncomingGuildMessage(
		e.GuildID,
		e.ChannelID,
		e.Message.Author.ID,
		e.Message.Author.Bot,
		e.Message.Author.System,
		e.Message.Content,
	)
}

func (b *Bot) handleIncomingGuildMessage(guildID, channelID, authorID snowflake.ID, isBot, isSystem bool, rawContent string) bool {
	if isBot || isSystem || guildID == 0 {
		return false
	}
	content := strings.TrimSpace(rawContent)
	if shouldIgnoreTTSMessage(content) {
		return false
	}

	vcID, monitoredTC, connected := b.pipeline.MonitoredChannels(guildID)
	if !connected {
		return false
	}
	// Fast-path filter before hitting SQLite.
	if !speech.ShouldMonitorChannel(vcID, monitoredTC, channelID, true) {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	req, guildCfg, _, err := b.resolveOrAssignUserSynthesisRequest(ctx, guildID.String(), authorID.String())
	if err != nil {
		b.logger.Warn("tts settings lookup failed; disabling TiV fallback for this message",
			slog.String("guild_id", guildID.String()),
			slog.Any("err", err),
		)
		guildCfg.AutoReadTextInVoice = false
	}
	if !speech.ShouldMonitorChannel(vcID, monitoredTC, channelID, guildCfg.AutoReadTextInVoice) {
		cancel()
		return false
	}
	if guildCfg.ReadVCMembersOnly && !b.pipeline.IsMemberInVC(guildID, authorID) {
		cancel()
		return false
	}
	dictRules := b.dictCache.Get(ctx, guildID.String())
	cancel()

	if _, err := b.pipeline.EnqueueText(
		guildID,
		channelID,
		content,
		req,
		dictRules,
		guildCfg.MaxChars,
		guildCfg.AutoReadTextInVoice,
	); err != nil {
		b.logger.Warn("failed to enqueue tts text",
			slog.String("guild_id", guildID.String()),
			slog.Any("err", err),
		)
		return false
	}
	return true
}

func (b *Bot) onGuildMemberTypingStart(e *events.GuildMemberTypingStart) {
	if e.GuildID == 0 {
		return
	}
	if e.UserID == e.Client().ID() {
		return
	}
	isBot := e.Member.User.Bot
	if !isBot && e.Member.User.ID == 0 {
		if m, ok := e.Client().Caches.Member(e.GuildID, e.UserID); ok && m.User.Bot {
			isBot = true
		}
	}
	b.handleTypingStart(e.GuildID, e.ChannelID, e.UserID, isBot)
}

// handleTypingStart enforces the 4 conditions for predictive voicevox-go prewarming:
//  1. Bot connected to VC in guildID
//  2. Event channel matches monitored text channel (or TiV when auto_read_text_in_voice enabled)
//  3. Typing user is a non-bot member currently in that VC
//  4. Effective voice is voicevox and not warmed/synthesized within the 30s cooldown
func (b *Bot) handleTypingStart(guildID, channelID, userID snowflake.ID, isBot bool) {
	if isBot {
		return
	}
	// Condition 1: connected to VC.
	vcID, monitoredTC, connected := b.pipeline.MonitoredChannels(guildID)
	if !connected {
		return
	}
	// Fast channel check before DB.
	if !speech.ShouldMonitorChannel(vcID, monitoredTC, channelID, true) {
		return
	}
	// Condition 3: typing user currently inside that VC.
	if !b.pipeline.IsMemberInVC(guildID, userID) {
		return
	}
	if !b.claimTypingGate(guildID, userID) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	req, guildCfg, _, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), userID.String())
	cancel()
	if err != nil {
		b.rollbackTypingGate(guildID, userID)
		b.logger.Debug("skipping TYPING_START prewarm due to settings lookup error",
			slog.String("guild_id", guildID.String()),
			slog.Any("err", err),
		)
		return
	}

	// Condition 2: matches monitored text channel respecting guild auto_read_text_in_voice setting.
	if !speech.ShouldMonitorChannel(vcID, monitoredTC, channelID, guildCfg.AutoReadTextInVoice) {
		return
	}
	// Condition 4: effective provider is chibi or voicevox and outside 30s cooldown window.
	if req.Provider == speech.ProviderChibi {
		go func() {
			if !b.runChibiPrewarm(guildID) {
				b.rollbackTypingGate(guildID, userID)
			}
		}()
		return
	}
	if req.Provider != speech.ProviderVoicevox {
		return
	}
	lease, ok := b.prewarm.TryAcquirePrewarm(req.StyleID)
	if !ok {
		return
	}

	styleID := req.StyleID
	go func() {
		if !b.runTypingPrewarmResult(guildID, styleID, lease) {
			b.rollbackTypingGate(guildID, userID)
		}
	}()
}

func (b *Bot) claimTypingGate(guildID, userID snowflake.ID) bool {
	return b.prewarmCoord.claimTypingGate(guildID, userID)
}

func (b *Bot) rollbackTypingGate(guildID, userID snowflake.ID) {
	b.prewarmCoord.rollbackTypingGate(guildID, userID)
}

func (b *Bot) invalidateGuildSettings(guildID string) {
	b.settingsCache.InvalidateGuild(guildID)
	if gid, err := snowflake.Parse(guildID); err == nil {
		b.prewarmCoord.clearGuildTypingGate(gid)
	}
}

func (b *Bot) invalidateUserPref(guildID, userID string) {
	b.settingsCache.InvalidateUser(guildID, userID)
	if uid, err := snowflake.Parse(userID); err == nil {
		b.prewarmCoord.clearUserTypingGate(guildID, uid)
	}
}

func (b *Bot) cancelGuildPrewarms(guildID snowflake.ID) {
	b.prewarmCoord.cancelGuildPrewarms(guildID)
}

func (b *Bot) cancelAllPrewarms() {
	b.prewarmCoord.cancelAllPrewarms()
}

func (b *Bot) runTypingPrewarm(guildID snowflake.ID, styleID int, lease speech.PrewarmLease) {
	_ = b.prewarmCoord.runTypingPrewarmResult(guildID, styleID, lease)
}

func (b *Bot) runTypingPrewarmResult(guildID snowflake.ID, styleID int, lease speech.PrewarmLease) bool {
	return b.prewarmCoord.runTypingPrewarmResult(guildID, styleID, lease)
}

func (b *Bot) runChibiPrewarm(guildID snowflake.ID) bool {
	return b.prewarmCoord.runChibiPrewarm(guildID)
}

// handleJoinPrewarm warms ONLY the /join caller's voice model asynchronously when using chibi or voicevox.
// Cooldown is stamped ONLY after /v1/prewarm succeeds (inside VoicevoxClient.Prewarm).
// When the caller uses openjtalk or chibi, zero requests are sent so voicevox-go stays asleep.
func (b *Bot) handleJoinPrewarm(guildID, callerID snowflake.ID) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	req, _, _, err := b.resolveUserSynthesisRequest(ctx, guildID.String(), callerID.String())
	cancel()
	if err != nil {
		b.logger.Debug("skipping caller /join prewarm due to settings lookup error",
			slog.String("guild_id", guildID.String()),
			slog.Any("err", err),
		)
		return
	}

	if req.Provider == speech.ProviderChibi {
		go b.runChibiPrewarm(guildID)
		return
	}
	if req.Provider != speech.ProviderVoicevox {
		return
	}
	styleID := req.StyleID

	go b.runJoinPrewarm(guildID, styleID)
}

func (b *Bot) runJoinPrewarm(guildID snowflake.ID, styleID int) {
	b.prewarmCoord.runJoinPrewarm(guildID, styleID)
}

type disgoVoiceInspector struct {
	client *bot.Client
}

func (d disgoVoiceInspector) IsStageChannel(channelID snowflake.ID) bool {
	if d.client == nil || channelID == 0 {
		return false
	}
	ch, ok := d.client.Caches.Channel(channelID)
	return ok && ch.Type() == discord.ChannelTypeGuildStageVoice
}

func (d disgoVoiceInspector) NonBotMemberCount(guildID, channelID snowflake.ID) (int, bool) {
	if d.client == nil || guildID == 0 || channelID == 0 {
		return 0, false
	}
	count := 0
	for vs := range d.client.Caches.VoiceStates(guildID) {
		if vs.ChannelID == nil || *vs.ChannelID != channelID || vs.UserID == d.client.ID() {
			continue
		}
		if m, ok := d.client.Caches.Member(guildID, vs.UserID); ok && m.User.Bot {
			continue
		}
		count++
	}
	return count, true
}

func (d disgoVoiceInspector) IsMemberInChannel(guildID, channelID, userID snowflake.ID) (bool, bool) {
	if d.client == nil || guildID == 0 || channelID == 0 || userID == 0 {
		return false, false
	}
	vs, ok := d.client.Caches.VoiceState(guildID, userID)
	if !ok || vs.ChannelID == nil {
		return false, true
	}
	return *vs.ChannelID == channelID, true
}
