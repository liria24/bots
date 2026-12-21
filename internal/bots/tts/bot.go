package tts

import (
	"container/list"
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
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const (
	defaultStatusMessage = "Let me in with /join"
	prewarmCallTimeout   = 60 * time.Second
	autoReconnectMaxAgeS = 120
)

// Config configures the private TTS bot module (`tts`).
type Config struct {
	Token                string
	OwnerGuildID         snowflake.ID
	VoicevoxMode         string
	VoicevoxURL          string
	VoicevoxAPIKey       string
	VoicevoxBin          string
	VoicevoxUnixSocket   string
	VoicevoxModelsDir    string
	VoicevoxVVMTier      string
	VoicevoxVVMTierSet   bool
	VoicevoxLazyCacheDir string
	VoicevoxVVMBaseURL   string
	VoicevoxMaxRSSMB     int
	VoicevoxIdleTTL      time.Duration
	VoicevoxStopGrace    time.Duration
	OpenJTalkBin         string
	OpenJTalkWorkerBin   string
	OpenJTalkUnixSocket  string
	OpenJTalkDicDir      string
	OpenJTalkVoiceDir    string
	OpenJTalkConcurrency int
	OpenJTalkIdleTTL     time.Duration
	OpenJTalkStopGrace   time.Duration
	ChibiModelsDir       string
	ChibiIdleTTL         time.Duration
	ChibiStopGrace       time.Duration
	ChibiMaxConcurrency  int
	SingleEngineMode     bool
	SingleEngineCooldown time.Duration
	LogLevel             slog.Level
}

// Bot implements the private owner VC reader module (`tts`) supporting built-in Open JTalk,
// lazy-loaded Chibi-TTS, and embedded on-demand (or remote) voicevox-go with smart prewarming and unload.
type Bot struct {
	cfg           Config
	store         *store.Store
	authz         *authz.Authorizer
	guard         *guildguard.Guard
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

	mu                sync.Mutex
	client            *bot.Client
	healthy           atomic.Bool
	prewarmMu         sync.Mutex
	prewarmSeq        uint64
	guildPrewarms     map[snowflake.ID]map[uint64]context.CancelFunc
	typingGateMu      sync.Mutex
	typingPrewarmGate map[typingGateKey]time.Time
}

type typingGateKey struct {
	guildID snowflake.ID
	userID  snowflake.ID
}

type userPrefCacheKey struct {
	guildID string
	userID  string
}

const (
	maxGuildSettingsCache = 256
	maxUserPrefsCache     = 1024
)

type guildCacheEntry struct {
	key   string
	value store.TTSGuildSettings
}

type userPrefCacheEntry struct {
	key   userPrefCacheKey
	value *store.TTSUserPref
}

type ttsSettingsCache struct {
	mu                 sync.Mutex
	maxGuilds          int
	maxUsers           int
	guildLRU           *list.List
	guildMap           map[string]*list.Element
	guildInFlight      map[string]int
	guildGen           map[string]uint64
	userLRU            *list.List
	userMap            map[userPrefCacheKey]*list.Element
	userKeyInFlight    map[userPrefCacheKey]int
	userKeyGen         map[userPrefCacheKey]uint64
	userGlobalInFlight map[string]int
	userGlobalGen      map[string]uint64
}

func newTTSSettingsCache() *ttsSettingsCache {
	return newTTSSettingsCacheWithLimits(maxGuildSettingsCache, maxUserPrefsCache)
}

func newTTSSettingsCacheWithLimits(maxGuilds, maxUsers int) *ttsSettingsCache {
	if maxGuilds <= 0 {
		maxGuilds = maxGuildSettingsCache
	}
	if maxUsers <= 0 {
		maxUsers = maxUserPrefsCache
	}
	return &ttsSettingsCache{
		maxGuilds:          maxGuilds,
		maxUsers:           maxUsers,
		guildLRU:           list.New(),
		guildMap:           make(map[string]*list.Element),
		guildInFlight:      make(map[string]int),
		guildGen:           make(map[string]uint64),
		userLRU:            list.New(),
		userMap:            make(map[userPrefCacheKey]*list.Element),
		userKeyInFlight:    make(map[userPrefCacheKey]int),
		userKeyGen:         make(map[userPrefCacheKey]uint64),
		userGlobalInFlight: make(map[string]int),
		userGlobalGen:      make(map[string]uint64),
	}
}

func cloneTTSUserPref(p *store.TTSUserPref) *store.TTSUserPref {
	if p == nil {
		return nil
	}
	cp := *p
	if p.AlphaScale != nil {
		a := *p.AlphaScale
		cp.AlphaScale = &a
	}
	return &cp
}

func (c *ttsSettingsCache) GetGuildSettings(ctx context.Context, st *store.Store, guildID string) (store.TTSGuildSettings, error) {
	if c == nil || st == nil {
		return st.GetTTSGuildSettings(ctx, guildID)
	}
	c.mu.Lock()
	if elem, ok := c.guildMap[guildID]; ok {
		c.guildLRU.MoveToFront(elem)
		val := elem.Value.(*guildCacheEntry).value
		c.mu.Unlock()
		return val, nil
	}
	c.guildInFlight[guildID]++
	gen := c.guildGen[guildID]
	c.mu.Unlock()

	loaded, err := st.GetTTSGuildSettings(ctx, guildID)

	c.mu.Lock()
	unchanged := c.guildGen[guildID] == gen
	if n := c.guildInFlight[guildID] - 1; n <= 0 {
		delete(c.guildInFlight, guildID)
		delete(c.guildGen, guildID)
	} else {
		c.guildInFlight[guildID] = n
	}
	if err == nil && unchanged {
		if elem, ok := c.guildMap[guildID]; ok {
			elem.Value.(*guildCacheEntry).value = loaded
			c.guildLRU.MoveToFront(elem)
		} else {
			elem := c.guildLRU.PushFront(&guildCacheEntry{key: guildID, value: loaded})
			c.guildMap[guildID] = elem
			for c.guildLRU.Len() > c.maxGuilds {
				oldest := c.guildLRU.Back()
				if oldest == nil {
					break
				}
				c.guildLRU.Remove(oldest)
				delete(c.guildMap, oldest.Value.(*guildCacheEntry).key)
			}
		}
	}
	c.mu.Unlock()
	return loaded, err
}

func (c *ttsSettingsCache) ResolveUserPref(ctx context.Context, st *store.Store, guildID, userID string) (*store.TTSUserPref, error) {
	if c == nil || st == nil {
		return st.ResolveTTSUserPref(ctx, guildID, userID)
	}
	key := userPrefCacheKey{guildID: guildID, userID: userID}
	c.mu.Lock()
	if elem, ok := c.userMap[key]; ok {
		c.userLRU.MoveToFront(elem)
		val := cloneTTSUserPref(elem.Value.(*userPrefCacheEntry).value)
		c.mu.Unlock()
		return val, nil
	}
	c.userKeyInFlight[key]++
	keyGen := c.userKeyGen[key]
	c.userGlobalInFlight[userID]++
	globalGen := c.userGlobalGen[userID]
	c.mu.Unlock()

	loaded, err := st.ResolveTTSUserPref(ctx, guildID, userID)

	c.mu.Lock()
	unchanged := c.userKeyGen[key] == keyGen && c.userGlobalGen[userID] == globalGen
	if n := c.userKeyInFlight[key] - 1; n <= 0 {
		delete(c.userKeyInFlight, key)
		delete(c.userKeyGen, key)
	} else {
		c.userKeyInFlight[key] = n
	}
	if n := c.userGlobalInFlight[userID] - 1; n <= 0 {
		delete(c.userGlobalInFlight, userID)
		delete(c.userGlobalGen, userID)
	} else {
		c.userGlobalInFlight[userID] = n
	}
	if err == nil && unchanged {
		cp := cloneTTSUserPref(loaded)
		if elem, ok := c.userMap[key]; ok {
			elem.Value.(*userPrefCacheEntry).value = cp
			c.userLRU.MoveToFront(elem)
		} else {
			elem := c.userLRU.PushFront(&userPrefCacheEntry{key: key, value: cp})
			c.userMap[key] = elem
			for c.userLRU.Len() > c.maxUsers {
				oldest := c.userLRU.Back()
				if oldest == nil {
					break
				}
				c.userLRU.Remove(oldest)
				delete(c.userMap, oldest.Value.(*userPrefCacheEntry).key)
			}
		}
	}
	c.mu.Unlock()
	return loaded, err
}

func (c *ttsSettingsCache) InvalidateGuild(guildID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if elem, ok := c.guildMap[guildID]; ok {
		c.guildLRU.Remove(elem)
		delete(c.guildMap, guildID)
	}
	if c.guildInFlight[guildID] > 0 {
		c.guildGen[guildID]++
	}
	c.mu.Unlock()
}

func (c *ttsSettingsCache) InvalidateUser(guildID, userID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if guildID == "" {
		for k, elem := range c.userMap {
			if k.userID == userID {
				c.userLRU.Remove(elem)
				delete(c.userMap, k)
			}
		}
		if c.userGlobalInFlight[userID] > 0 {
			c.userGlobalGen[userID]++
		}
	} else {
		key := userPrefCacheKey{guildID: guildID, userID: userID}
		if elem, ok := c.userMap[key]; ok {
			c.userLRU.Remove(elem)
			delete(c.userMap, key)
		}
		if c.userKeyInFlight[key] > 0 {
			c.userKeyGen[key]++
		}
	}
	c.mu.Unlock()
}

// NewBot creates a new TTS Bot module wired with Open JTalk, embedded/remote voicevox-go,
// smart prewarm/unload, guild dictionary caching, and bounded audio caching.
func NewBot(cfg Config, st *store.Store, az *authz.Authorizer, guard *guildguard.Guard, logger *slog.Logger) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	l := logger.With(slog.String("module", "tts"))
	catalog := speech.NewSpeakerCatalog(st, l)
	prewarm := speech.NewPrewarmTracker(speech.DefaultPrewarmCooldown)

	mode := strings.ToLower(strings.TrimSpace(cfg.VoicevoxMode))
	if mode == "" {
		if strings.TrimSpace(cfg.VoicevoxURL) == "" {
			mode = speech.VoicevoxModeEmbedded
		} else {
			mode = speech.VoicevoxModeRemote
		}
	}

	cooldown := cfg.SingleEngineCooldown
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
		BaseMaxRSSMB: cfg.VoicevoxMaxRSSMB,
		ApplyPolicy: func(ctx context.Context, policy speech.VoicevoxPoolPolicy) error {
			if vv == nil {
				return nil
			}
			return vv.UpdatePoolPolicy(ctx, policy)
		},
		Logger: l,
	})
	vvOpts := []speech.VoicevoxOption{
		speech.WithVoicevoxAPIKey(cfg.VoicevoxAPIKey),
		speech.WithSpeakerCatalog(catalog),
		speech.WithPrewarmTracker(prewarm),
		speech.WithVoicevoxOnModelUsed(residency.RecordVoicevoxModel),
	}
	if cfg.SingleEngineMode {
		vvOpts = append(vvOpts, speech.WithVoicevoxBeforeLoad(func(_ context.Context) {
			if !residency.ShouldEnforceSingleEngine() {
				return
			}
			if chibi != nil {
				chibi.TryUnloadIfIdleFor(cooldown)
			}
		}))
	}
	if mode == speech.VoicevoxModeEmbedded {
		vvSup = speech.NewVoicevoxSupervisor(speech.VoicevoxSupervisorConfig{
			BinaryPath:      cfg.VoicevoxBin,
			SocketPath:      cfg.VoicevoxUnixSocket,
			ModelsDir:       cfg.VoicevoxModelsDir,
			OpenJTalkDicDir: cfg.OpenJTalkDicDir,
			VVMTier:         cfg.VoicevoxVVMTier,
			VVMTierSet:      cfg.VoicevoxVVMTierSet,
			LazyCacheDir:    cfg.VoicevoxLazyCacheDir,
			MaxRSSMB:        cfg.VoicevoxMaxRSSMB,
			VVMBaseURL:      cfg.VoicevoxVVMBaseURL,
			IdleTTL:         cfg.VoicevoxIdleTTL,
			StopGrace:       cfg.VoicevoxStopGrace,
			LogLevel:        cfg.LogLevel,
			OnExit:          prewarm.Reset,
			OnReady: func(ctx context.Context) {
				if err := residency.ApplyCurrentPolicy(ctx); err != nil {
					l.Debug("failed to apply initial residency policy to voicevox-go", slog.Any("err", err))
				}
			},
		}, l)
		vvOpts = append(vvOpts, speech.WithVoicevoxSupervisor(vvSup))
		vv = speech.NewVoicevoxClient("", nil, st, l, vvOpts...)
	} else {
		wakeup = speech.NewWakeupGate(cfg.VoicevoxURL, l)
		vv = speech.NewVoicevoxClient(cfg.VoicevoxURL, wakeup, st, l, vvOpts...)
	}

	sharedEnc := speech.NewOpusEncoder()
	ojt := speech.NewOpenJTalkProvider(speech.OpenJTalkConfig{
		BinaryPath:     cfg.OpenJTalkBin,
		WorkerBin:      cfg.OpenJTalkWorkerBin,
		SocketPath:     cfg.OpenJTalkUnixSocket,
		DicDir:         cfg.OpenJTalkDicDir,
		VoiceDir:       cfg.OpenJTalkVoiceDir,
		MaxConcurrency: cfg.OpenJTalkConcurrency,
		IdleTTL:        cfg.OpenJTalkIdleTTL,
		StopGrace:      cfg.OpenJTalkStopGrace,
		LogLevel:       cfg.LogLevel,
		OpusEncoder:    sharedEnc,
	}, l)
	chibiCfg := speech.ChibiConfig{
		ModelsDir:      cfg.ChibiModelsDir,
		IdleTTL:        cfg.ChibiIdleTTL,
		StopGrace:      cfg.ChibiStopGrace,
		MaxConcurrency: cfg.ChibiMaxConcurrency,
		OpusEncoder:    sharedEnc,
	}
	if cfg.SingleEngineMode {
		chibiCfg.BeforeLoad = func(ctx context.Context) {
			if vv == nil || !residency.ShouldEnforceSingleEngine() {
				return
			}
			uCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			vv.TryUnloadIfIdleFor(uCtx, cooldown)
		}
	}
	chibi = speech.NewChibiProvider(chibiCfg, l)
	telemetry := speech.NewTelemetryCollector(speech.TelemetryCollectorConfig{
		Store:               st,
		Residency:           residency,
		VoicevoxSupervisor:  vvSup,
		OpenJTalkSupervisor: ojt.Supervisor(),
		Logger:              l,
	})
	router := speech.NewRouter(st, l, []speech.RouterOption{speech.WithRouterTelemetry(telemetry)}, ojt, chibi, vv)
	dictCache := speech.NewDictCache(st, l)
	pipeline := speech.NewPipeline(router, l)

	b := &Bot{
		cfg:               cfg,
		store:             st,
		authz:             az,
		guard:             guard,
		emojis:            appemoji.NewRegistry(l),
		catalog:           catalog,
		prewarm:           prewarm,
		vvSupervisor:      vvSup,
		wakeup:            wakeup,
		voicevox:          vv,
		chibi:             chibi,
		openjtalk:         ojt,
		residency:         residency,
		telemetry:         telemetry,
		router:            router,
		dictCache:         dictCache,
		settingsCache:     newTTSSettingsCache(),
		pipeline:          pipeline,
		logger:            l,
		nowFn:             time.Now,
		guildPrewarms:     make(map[snowflake.ID]map[uint64]context.CancelFunc),
		typingPrewarmGate: make(map[typingGateKey]time.Time),
	}

	if vvSup != nil {
		pipeline.SetOnSessionJoined(func(_ snowflake.ID) {
			vvSup.CancelScheduledStop()
			ojt.CancelScheduledStop()
			chibi.CancelScheduledUnload()
			active := pipeline.ActiveSessionCount()
			residency.OnSessionsChanged(active)
			telemetry.ObserveActiveVCs(active)
		})
		pipeline.SetOnAllSessionsClosed(func(_ context.Context) {
			b.cancelAllPrewarms()
			residency.OnSessionsChanged(0)
			telemetry.ObserveActiveVCs(0)
			vvSup.ScheduleStop()
			ojt.ScheduleStop()
			chibi.ScheduleUnload()
		})
	} else {
		pipeline.SetOnSessionJoined(func(_ snowflake.ID) {
			ojt.CancelScheduledStop()
			chibi.CancelScheduledUnload()
			active := pipeline.ActiveSessionCount()
			residency.OnSessionsChanged(active)
			telemetry.ObserveActiveVCs(active)
		})
		pipeline.SetOnAllSessionsClosed(func(ctx context.Context) {
			b.cancelAllPrewarms()
			residency.OnSessionsChanged(0)
			telemetry.ObserveActiveVCs(0)
			ojt.ScheduleStop()
			chibi.ScheduleUnload()
			if err := b.voicevox.UnloadAll(ctx); err != nil {
				b.logger.Debug("voicevox /v1/unload failed on zero active sessions", slog.Any("err", err))
			}
		})
	}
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
	defer telCancel()
	go b.telemetry.Run(telCtx)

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
		),
		bot.WithEventManagerConfigOpts(
			bot.WithAsyncEventsEnabled(),
		),
		bot.WithEventListenerFunc(b.onReady),
		bot.WithEventListenerFunc(b.onGuildReady),
		bot.WithEventListenerFunc(b.onGuildAvailable),
		bot.WithEventListenerFunc(b.onGuildJoin),
		bot.WithEventListenerFunc(b.handleCommand),
		bot.WithEventListenerFunc(b.handleComponent),
		bot.WithEventListenerFunc(b.handleModalSubmit),
		bot.WithEventListenerFunc(b.onAutocomplete),
		bot.WithEventListenerFunc(b.onGuildVoiceStateUpdate),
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

	b.enforceReadyGuilds(client, e.Guilds)
}

func (b *Bot) onGuildReady(e *events.GuildReady) {
	b.enforceGuildAsync(e.Client(), e.Guild.ID)
	if b.guard != nil && !b.guard.IsAllowed(e.Guild.ID) {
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

func (b *Bot) onGuildAvailable(e *events.GuildAvailable) {
	b.enforceGuildAsync(e.Client(), e.Guild.ID)
}

func (b *Bot) onGuildJoin(e *events.GuildJoin) {
	b.enforceGuildAsync(e.Client(), e.Guild.ID)
}

func (b *Bot) enforceReadyGuilds(client *bot.Client, readyGuilds []discord.UnavailableGuild) {
	if client == nil || b.guard == nil {
		return
	}
	guilds := make([]discord.UnavailableGuild, 0, len(readyGuilds))
	guilds = append(guilds, readyGuilds...)
	for g := range client.Caches.Guilds() {
		guilds = append(guilds, discord.UnavailableGuild{ID: g.ID})
	}
	if len(guilds) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		b.guard.EnforceUnavailableGuilds(ctx, client.Rest, guilds)
	}()
}

func (b *Bot) enforceGuildAsync(client *bot.Client, guildID snowflake.ID) {
	if client == nil || b.guard == nil || b.guard.IsAllowed(guildID) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		b.guard.EnforceGuildMembership(ctx, client.Rest, guildID)
	}()
}

func (b *Bot) onGuildVoiceStateUpdate(e *events.GuildVoiceStateUpdate) {
	if !b.guard.IsAllowed(e.VoiceState.GuildID) {
		return
	}
	b.pipeline.HandleVoiceStateUpdate(e.VoiceState, e.Member.User.Bot)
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
	if isBot || isSystem {
		return false
	}
	if !b.guard.IsAllowed(guildID) {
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
	if !b.guard.IsAllowed(e.GuildID) {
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
	now := b.nowFn()
	key := typingGateKey{guildID: guildID, userID: userID}
	b.typingGateMu.Lock()
	defer b.typingGateMu.Unlock()
	if b.typingPrewarmGate == nil {
		b.typingPrewarmGate = make(map[typingGateKey]time.Time)
	}
	if last, ok := b.typingPrewarmGate[key]; ok && now.Sub(last) < speech.DefaultPrewarmCooldown {
		return false
	}
	if len(b.typingPrewarmGate) > 1024 {
		cutoff := now.Add(-speech.DefaultPrewarmCooldown)
		for k, ts := range b.typingPrewarmGate {
			if ts.Before(cutoff) {
				delete(b.typingPrewarmGate, k)
			}
		}
	}
	b.typingPrewarmGate[key] = now
	return true
}

func (b *Bot) rollbackTypingGate(guildID, userID snowflake.ID) {
	b.typingGateMu.Lock()
	delete(b.typingPrewarmGate, typingGateKey{guildID: guildID, userID: userID})
	b.typingGateMu.Unlock()
}

func (b *Bot) invalidateGuildSettings(guildID string) {
	b.settingsCache.InvalidateGuild(guildID)
	if gid, err := snowflake.Parse(guildID); err == nil {
		b.typingGateMu.Lock()
		for k := range b.typingPrewarmGate {
			if k.guildID == gid {
				delete(b.typingPrewarmGate, k)
			}
		}
		b.typingGateMu.Unlock()
	}
}

func (b *Bot) invalidateUserPref(guildID, userID string) {
	b.settingsCache.InvalidateUser(guildID, userID)
	if uid, err := snowflake.Parse(userID); err == nil {
		b.typingGateMu.Lock()
		if guildID == "" {
			for k := range b.typingPrewarmGate {
				if k.userID == uid {
					delete(b.typingPrewarmGate, k)
				}
			}
		} else if gid, err := snowflake.Parse(guildID); err == nil {
			delete(b.typingPrewarmGate, typingGateKey{guildID: gid, userID: uid})
		}
		b.typingGateMu.Unlock()
	}
}

func (b *Bot) beginPrewarmContext(guildID snowflake.ID) (context.Context, func(), bool) {
	b.prewarmMu.Lock()
	if b.pipeline.ActiveSessionCount() == 0 {
		b.prewarmMu.Unlock()
		return nil, nil, false
	}
	if _, _, connected := b.pipeline.MonitoredChannels(guildID); !connected {
		b.prewarmMu.Unlock()
		return nil, nil, false
	}
	pCtx, pCancel := context.WithTimeout(context.Background(), prewarmCallTimeout)
	b.prewarmSeq++
	id := b.prewarmSeq
	if b.guildPrewarms[guildID] == nil {
		b.guildPrewarms[guildID] = make(map[uint64]context.CancelFunc)
	}
	b.guildPrewarms[guildID][id] = pCancel
	b.prewarmMu.Unlock()

	cleanup := func() {
		pCancel()
		b.prewarmMu.Lock()
		if m := b.guildPrewarms[guildID]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(b.guildPrewarms, guildID)
			}
		}
		b.prewarmMu.Unlock()
	}
	return pCtx, cleanup, true
}

func (b *Bot) cancelGuildPrewarms(guildID snowflake.ID) {
	b.prewarmMu.Lock()
	m := b.guildPrewarms[guildID]
	delete(b.guildPrewarms, guildID)
	cancels := make([]context.CancelFunc, 0, len(m))
	for _, fn := range m {
		cancels = append(cancels, fn)
	}
	b.prewarmMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (b *Bot) cancelAllPrewarms() {
	b.prewarmMu.Lock()
	var cancels []context.CancelFunc
	for gid, m := range b.guildPrewarms {
		for _, fn := range m {
			cancels = append(cancels, fn)
		}
		delete(b.guildPrewarms, gid)
	}
	b.prewarmMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (b *Bot) runTypingPrewarm(guildID snowflake.ID, styleID int, lease speech.PrewarmLease) {
	_ = b.runTypingPrewarmResult(guildID, styleID, lease)
}

func (b *Bot) runTypingPrewarmResult(guildID snowflake.ID, styleID int, lease speech.PrewarmLease) bool {
	pCtx, cleanup, ok := b.beginPrewarmContext(guildID)
	if !ok {
		b.prewarm.Rollback(lease)
		return false
	}
	defer cleanup()
	if err := b.voicevox.Prewarm(pCtx, []int{styleID}, true); err != nil {
		b.prewarm.Rollback(lease)
		b.logger.Debug("predictive TYPING_START prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Int("style_id", styleID),
			slog.Any("err", err),
		)
		return false
	}
	return true
}

func (b *Bot) runChibiPrewarm(guildID snowflake.ID) bool {
	if b.chibi == nil {
		return false
	}
	pCtx, cleanup, ok := b.beginPrewarmContext(guildID)
	if !ok {
		return false
	}
	defer cleanup()
	if err := b.chibi.Prewarm(pCtx); err != nil {
		b.logger.Debug("chibi prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Any("err", err),
		)
		return false
	}
	return true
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
	lease, ok := b.prewarm.TryAcquirePrewarm(styleID)
	if !ok {
		return
	}
	pCtx, cleanup, ok := b.beginPrewarmContext(guildID)
	if !ok {
		b.prewarm.Rollback(lease)
		return
	}
	defer cleanup()
	if err := b.voicevox.Prewarm(pCtx, []int{styleID}, false); err != nil {
		b.prewarm.Rollback(lease)
		b.logger.Debug("caller /join prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Int("style_id", styleID),
			slog.Any("err", err),
		)
	}
}

func (b *Bot) defaultGuildSettings(guildID string) store.TTSGuildSettings {
	return store.TTSGuildSettings{
		GuildID:             guildID,
		DefaultProvider:     speech.ProviderOpenJTalk,
		DefaultVoiceID:      speech.DefaultOpenJTalkVoiceID,
		AutoAssignOpenJTalk: false,
		StyleID:             speech.DefaultStyleID,
		SpeedScale:          1.0,
		VolumePercent:       speech.DefaultVolumePercent,
		MaxChars:            speech.DefaultMaxChunkRunes,
		AutoReadTextInVoice: true,
		ReadVCMembersOnly:   false,
		AllowMemberDict:     true,
	}
}

func (b *Bot) resolveUserSynthesisRequest(ctx context.Context, guildID, userID string) (speech.SynthesisRequest, store.TTSGuildSettings, string, error) {
	guildCfg := b.defaultGuildSettings(guildID)
	if b.store != nil {
		loaded, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildID)
		if err != nil {
			return speech.NormalizeRequest(speech.SynthesisRequest{
				Provider:      guildCfg.DefaultProvider,
				VoiceID:       guildCfg.DefaultVoiceID,
				SpeedScale:    guildCfg.SpeedScale,
				VolumePercent: guildCfg.VolumePercent,
			}), guildCfg, "guild_default", err
		}
		guildCfg = loaded

		pref, err := b.settingsCache.ResolveUserPref(ctx, b.store, guildID, userID)
		if err != nil {
			return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", err
		}
		if pref != nil {
			if pref.IsAuto {
				if !guildCfg.AutoAssignOpenJTalk {
					return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", nil
				}
				req := speech.NormalizeRequest(speech.SynthesisRequest{
					Provider:      pref.Provider,
					VoiceID:       pref.VoiceID,
					StyleID:       pref.StyleID,
					SpeedScale:    pref.SpeedScale,
					PitchScale:    pref.PitchScale,
					AlphaScale:    pref.AlphaScale,
					VolumePercent: guildCfg.VolumePercent,
				})
				return req, guildCfg, "guild_auto_assigned", nil
			}
			source := "global_pref"
			if pref.GuildID != "" {
				source = "guild_override"
			}
			req := speech.NormalizeRequest(speech.SynthesisRequest{
				Provider:      pref.Provider,
				VoiceID:       pref.VoiceID,
				StyleID:       pref.StyleID,
				SpeedScale:    pref.SpeedScale,
				PitchScale:    pref.PitchScale,
				AlphaScale:    pref.AlphaScale,
				VolumePercent: guildCfg.VolumePercent,
			})
			return req, guildCfg, source, nil
		}
	}

	req := b.resolveGuildDefaultRequest(guildCfg)
	source := "guild_default"
	if guildCfg.AutoAssignOpenJTalk {
		source = "guild_auto_pending"
	}
	return req, guildCfg, source, nil
}

func (b *Bot) resolveOrAssignUserSynthesisRequest(ctx context.Context, guildID, userID string) (speech.SynthesisRequest, store.TTSGuildSettings, string, error) {
	req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil || source != "guild_auto_pending" || b.store == nil {
		return req, guildCfg, source, err
	}
	return b.assignRandomUserVoice(ctx, guildID, userID, guildCfg)
}

func (b *Bot) buildGuildUsageCounts(ctx context.Context, guildID string) map[speech.RandomVoiceCandidate]int {
	counts := make(map[speech.RandomVoiceCandidate]int)
	if b.store == nil {
		return counts
	}
	prefs, err := b.store.ListGuildUserPrefs(ctx, guildID)
	if err != nil {
		return counts
	}
	for _, p := range prefs {
		c := speech.RandomVoiceCandidate{
			Provider:   p.Provider,
			VoiceID:    p.VoiceID,
			StyleID:    p.StyleID,
			PitchScale: p.PitchScale,
		}
		if p.Provider == speech.ProviderVoicevox {
			c.VoiceID = ""
			c.PitchScale = speech.ClampVoicevoxPitch(c.PitchScale)
		} else {
			c.StyleID = 0
		}
		counts[c]++
	}
	return counts
}

func (b *Bot) assignRandomUserVoice(ctx context.Context, guildID, userID string, guildCfg store.TTSGuildSettings) (speech.SynthesisRequest, store.TTSGuildSettings, string, error) {
	pool := speech.RandomVoicePool(guildCfg.DefaultProvider, b.catalog)
	counts := b.buildGuildUsageCounts(ctx, guildID)
	pick, ok := speech.PickRandomVoiceCandidate(pool, counts, nil, nil)
	if !ok {
		return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", nil
	}

	styleID := speech.DefaultStyleID
	voiceID := pick.VoiceID
	if pick.Provider == speech.ProviderVoicevox {
		styleID = pick.StyleID
		voiceID = ""
	}
	newPref := store.TTSUserPref{
		GuildID:    guildID,
		UserID:     userID,
		Provider:   pick.Provider,
		VoiceID:    voiceID,
		StyleID:    styleID,
		SpeedScale: guildCfg.SpeedScale,
		PitchScale: pick.PitchScale,
		IsAuto:     true,
	}
	if _, err := b.store.InsertTTSUserPrefIfAbsent(ctx, newPref); err != nil {
		b.logger.Warn("failed to persist lazy random voice assignment",
			slog.String("guild_id", guildID),
			slog.String("user_id", userID),
			slog.Any("err", err),
		)
		return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", nil
	}
	b.invalidateUserPref(guildID, userID)
	return b.resolveUserSynthesisRequest(ctx, guildID, userID)
}

func (b *Bot) rerollUserRandomVoice(ctx context.Context, guildID, userID string) (speech.SynthesisRequest, store.TTSGuildSettings, string, string, error) {
	curReq, guildCfg, _, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil {
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", err
	}
	pool := speech.RandomVoicePool(guildCfg.DefaultProvider, b.catalog)
	counts := b.buildGuildUsageCounts(ctx, guildID)
	exclude := speech.RandomVoiceCandidate{
		Provider:   curReq.Provider,
		VoiceID:    curReq.VoiceID,
		StyleID:    curReq.StyleID,
		PitchScale: curReq.PitchScale,
	}
	if curReq.Provider == speech.ProviderVoicevox {
		exclude.VoiceID = ""
	} else {
		exclude.StyleID = 0
	}
	pick, ok := speech.PickRandomVoiceCandidate(pool, counts, &exclude, nil)
	if !ok {
		return curReq, guildCfg, "guild_default", "⚠️ 抽選できる声が見つかりませんでした。", nil
	}

	styleID := speech.DefaultStyleID
	voiceID := pick.VoiceID
	if pick.Provider == speech.ProviderVoicevox {
		styleID = pick.StyleID
		voiceID = ""
	}

	isAuto := false
	if guildCfg.AutoAssignOpenJTalk {
		globalPref, gErr := b.store.GetTTSUserPref(ctx, "", userID)
		if gErr == nil && (globalPref == nil || globalPref.IsAuto) {
			isAuto = true
		}
	}

	if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID:    guildID,
		UserID:     userID,
		Provider:   pick.Provider,
		VoiceID:    voiceID,
		StyleID:    styleID,
		SpeedScale: curReq.SpeedScale,
		PitchScale: pick.PitchScale,
		IsAuto:     isAuto,
	}); err != nil {
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", err
	}
	b.invalidateUserPref(guildID, userID)
	updatedReq, updatedCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil {
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", err
	}
	label := b.formatVoiceLabel(updatedReq.Provider, updatedReq.VoiceID, updatedReq.StyleID)
	dice := b.emojis.Markdown(appemoji.EmojiTTSDice, "🎲")
	notice := fmt.Sprintf("%s ボイスを引き直しました: **%s**", dice, label)
	return updatedReq, updatedCfg, newSource, notice, nil
}

func (b *Bot) resolveGuildDefaultRequest(guildCfg store.TTSGuildSettings) speech.SynthesisRequest {
	switch guildCfg.DefaultProvider {
	case speech.ProviderVoicevox:
		return speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      speech.ProviderVoicevox,
			StyleID:       guildCfg.StyleID,
			SpeedScale:    guildCfg.SpeedScale,
			VolumePercent: guildCfg.VolumePercent,
		})
	case speech.ProviderChibi:
		voiceID := guildCfg.DefaultVoiceID
		if _, ok := speech.LookupChibiVoice(voiceID); !ok {
			voiceID = speech.DefaultChibiVoiceID
		}
		return speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      speech.ProviderChibi,
			VoiceID:       voiceID,
			SpeedScale:    guildCfg.SpeedScale,
			VolumePercent: guildCfg.VolumePercent,
		})
	default:
		return speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      speech.ProviderOpenJTalk,
			VoiceID:       guildCfg.DefaultVoiceID,
			SpeedScale:    guildCfg.SpeedScale,
			VolumePercent: guildCfg.VolumePercent,
		})
	}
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
