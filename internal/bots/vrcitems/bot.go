package vrcitemsbot

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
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
	"github.com/disgoorg/disgo/sharding"
	"github.com/liria24/bots/internal/platform"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/vrcitems"
	"github.com/liria24/bots/internal/vrcitems/sources/booth"
)

// Config configures the vrc-items public bot module.
type Config struct {
	Token              string
	Mode               string
	UseShardManager    bool
	ShardCount         int
	StaticBlockedShops []string
	StaticBlockedItems []string
	SourceRegistry     *vrcitems.SourceRegistry
	Sources            []vrcitems.ItemSource
}

// Bot manages the public vrc-items Discord client (zero privileged intents, minimal cache),
// catalog adaptive pollers, isolated Bot-token broadcaster, and OAuth2/debounced onboarding.
type Bot struct {
	cfg         Config
	store       *store.Store
	authz       *authz.Authorizer
	safety      *vrcitems.SafetyFilter
	broadcaster *vrcitems.Broadcaster
	onboarding  *vrcitems.OnboardingManager
	emojis      *appemoji.Registry
	sources     []vrcitems.ItemSource
	sourceMap   map[string]vrcitems.ItemSource
	alertFn     vrcitems.AlertFunc
	logger      *slog.Logger

	mu      sync.Mutex
	pollers map[string]*vrcitems.Poller
	client  *bot.Client
	healthy atomic.Bool
}

// NewBot constructs the vrc-items module.
func NewBot(
	cfg Config,
	st *store.Store,
	az *authz.Authorizer,
	onboarding *vrcitems.OnboardingManager,
	alertFn vrcitems.AlertFunc,
	logger *slog.Logger,
) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	rawSources := cfg.Sources
	if cfg.SourceRegistry != nil && len(cfg.SourceRegistry.All()) > 0 {
		rawSources = cfg.SourceRegistry.All()
	}
	if len(rawSources) == 0 {
		rawSources = []vrcitems.ItemSource{booth.NewSource()}
	}
	sources := make([]vrcitems.ItemSource, 0, len(rawSources))
	sourceMap := make(map[string]vrcitems.ItemSource, len(rawSources))
	for _, src := range rawSources {
		if src == nil || src.ID() == "" {
			continue
		}
		if _, dup := sourceMap[src.ID()]; dup {
			continue
		}
		sources = append(sources, src)
		sourceMap[src.ID()] = src
	}

	var vrcStore store.VRCItemsStore
	if st != nil {
		vrcStore = st
	}
	safety := vrcitems.NewSafetyFilter(vrcStore, cfg.StaticBlockedShops, cfg.StaticBlockedItems)
	broadcaster := vrcitems.NewBroadcaster(vrcStore, logger)
	emojis := appemoji.NewRegistry(logger)
	broadcaster.SetEmojis(emojis)
	return &Bot{
		cfg:         cfg,
		store:       st,
		authz:       az,
		safety:      safety,
		broadcaster: broadcaster,
		onboarding:  onboarding,
		emojis:      emojis,
		sources:     sources,
		sourceMap:   sourceMap,
		pollers:     make(map[string]*vrcitems.Poller, len(sources)),
		alertFn:     alertFn,
		logger:      logger.With(slog.String("module", "vrc-items")),
	}
}

// NewAlertFunc adapts a platform.AlertSink into a vrcitems.AlertFunc for silent-breakage alerts.
func NewAlertFunc(sink platform.AlertSink, logger *slog.Logger) vrcitems.AlertFunc {
	if sink == nil {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	return func(_ context.Context, sourceID string, consecutiveZeros int) {
		title := fmt.Sprintf("巡回異常検知: %s で連続 %d 回 0 件", sourceID, consecutiveZeros)
		body := fmt.Sprintf("HTTP 200 応答にも関わらず商品カードを 0 件しか抽出できない状態が %d 回連続しました。DOM 構造変更または Challenge 画面を確認してください。", consecutiveZeros)
		if _, err := sink.EnqueueSystemAlert(sourceID, "critical", title, body); err != nil {
			logger.Error("failed to enqueue silent breakage alert", slog.Any("err", err))
		}
	}
}

// Name returns the supervisor module name.
func (b *Bot) Name() string { return "vrc-items" }

// ShutdownPriority places vrc-items poller/onboarding teardown in the workers phase.
func (b *Bot) ShutdownPriority() int { return platform.ShutdownPriorityWorkers }

// Healthy reports whether the vrc-items bot module is active.
func (b *Bot) Healthy() bool { return b.healthy.Load() }

// Start connects the vrc-items Discord bot (Gateway or ShardManager) with zero privileged intents
// and starts the adaptive polling loops for all registered sources.
func (b *Bot) Start(ctx context.Context) error {
	pollers := make(map[string]*vrcitems.Poller, len(b.sources))
	for _, src := range b.sources {
		poller, err := vrcitems.NewPoller(
			ctx,
			src,
			b.store,
			b.safety,
			b.logger,
			vrcitems.WithMode(b.cfg.Mode),
			vrcitems.WithBroadcaster(b.broadcaster.Broadcast),
			vrcitems.WithAlertFunc(b.alertFn),
			vrcitems.WithPresenceUpdateFunc(func(pCtx context.Context, _ int64) {
				b.refreshAggregatedPresence(pCtx)
			}),
		)
		if err != nil {
			return fmt.Errorf("init vrc-items poller (%s): %w", src.ID(), err)
		}
		pollers[src.ID()] = poller
	}
	b.mu.Lock()
	b.pollers = pollers
	b.mu.Unlock()

	if b.cfg.Token == "" {
		b.logger.Warn("VRCITEMS_DISCORD_TOKEN not set; vrc-items Discord client disabled")
		b.healthy.Store(true)
		defer b.healthy.Store(false)
		b.runPollers(ctx, pollers)
		return nil
	}

	opts := []bot.ConfigOpt{
		// Strictly zero privileged intents & zero entity caching for minimal RAM at 1,000+ guilds.
		bot.WithCacheConfigOpts(
			cache.WithCaches(cache.FlagsNone),
		),
		bot.WithEventManagerConfigOpts(
			bot.WithAsyncEventsEnabled(),
		),
		bot.WithEventListenerFunc(b.onReady),
		bot.WithEventListenerFunc(b.onGuildJoin),
		bot.WithEventListenerFunc(b.onGuildLeave),
		bot.WithEventListenerFunc(b.onGuildChannelUpdate),
		bot.WithEventListenerFunc(b.handleCommand),
		bot.WithEventListenerFunc(b.handleComponent),
		bot.WithEventListenerFunc(b.handleModalSubmit),
	}

	useSharding := b.cfg.UseShardManager || b.cfg.ShardCount > 1
	if useSharding {
		shardOpts := []sharding.ConfigOpt{
			sharding.WithAutoScaling(true),
			sharding.WithGatewayConfigOpts(
				gateway.WithCompression(gateway.CompressionZlibPayload),
				gateway.WithIntents(gateway.IntentGuilds),
			),
		}
		if b.cfg.ShardCount > 0 {
			shardOpts = append(shardOpts, sharding.WithShardCount(b.cfg.ShardCount))
		}
		opts = append(opts, bot.WithShardManagerConfigOpts(shardOpts...))
	} else {
		opts = append(opts, bot.WithGatewayConfigOpts(
			gateway.WithCompression(gateway.CompressionZlibPayload),
			gateway.WithIntents(gateway.IntentGuilds),
		))
	}

	client, err := disgo.New(b.cfg.Token, opts...)
	if err != nil {
		return fmt.Errorf("vrc-items disgo.New: %w", err)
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
			b.broadcaster.SetClient(nil)
			if b.onboarding != nil {
				b.onboarding.SetRestClient(nil)
			}
			cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
			client.Close(cCtx)
			cCancel()
		}
	}()
	b.broadcaster.SetClient(client.Rest)
	if b.onboarding != nil {
		b.onboarding.SetRestClient(client.Rest)
	}

	app, err := client.Rest.GetCurrentApplication(rest.WithCtx(ctx))
	if err != nil {
		return fmt.Errorf("vrc-items GetCurrentApplication: %w", err)
	}
	if b.authz != nil {
		b.authz.SyncApplication(app)
	}
	syncCtx, syncCancel := context.WithTimeout(ctx, 10*time.Second)
	_ = b.emojis.Sync(syncCtx, client.Rest, app.ID, appemoji.VRCItemsSpecs())
	syncCancel()
	if _, err := client.Rest.SetGlobalCommands(app.ID, buildSlashCommandsForSources(b.sources), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("vrc-items SetGlobalCommands: %w", err)
	}

	if useSharding {
		if err := client.OpenShardManager(ctx); err != nil {
			return fmt.Errorf("vrc-items OpenShardManager: %w", err)
		}
	} else {
		if err := client.OpenGateway(ctx); err != nil {
			return fmt.Errorf("vrc-items OpenGateway: %w", err)
		}
	}

	b.healthy.Store(true)
	defer b.healthy.Store(false)

	b.runPollers(ctx, pollers)
	return nil
}

func (b *Bot) runPollers(ctx context.Context, pollers map[string]*vrcitems.Poller) {
	if len(pollers) == 0 {
		<-ctx.Done()
		return
	}
	var wg sync.WaitGroup
	for _, p := range pollers {
		poller := p
		wg.Go(func() {
			poller.Run(ctx)
		})
	}
	wg.Wait()
}

// Shutdown cancels pending onboarding debounces, waits for active poller broadcasts,
// and closes the Discord connection.
func (b *Bot) Shutdown(ctx context.Context) error {
	b.healthy.Store(false)
	if b.onboarding != nil {
		b.onboarding.Shutdown()
	}

	b.mu.Lock()
	pollers := make([]*vrcitems.Poller, 0, len(b.pollers))
	for _, p := range b.pollers {
		pollers = append(pollers, p)
	}
	client := b.client
	b.client = nil
	b.mu.Unlock()

	for _, p := range pollers {
		p.Shutdown(ctx)
	}
	if client != nil {
		client.Close(ctx)
	}
	return nil
}

func (b *Bot) onReady(e *events.Ready) {
	b.logger.Info("vrc-items logged in", slog.String("user", e.User.Tag()))
	if b.onboarding != nil {
		b.onboarding.SetBotAvatarURL(e.User.EffectiveAvatarURL())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b.refreshAggregatedPresence(ctx)
}

func (b *Bot) refreshAggregatedPresence(ctx context.Context) {
	if b.store == nil {
		b.updatePresence(ctx, nil)
		return
	}
	var sum int64
	var hasTotal bool
	for _, src := range b.sources {
		if st, err := b.store.GetSourceState(ctx, src.ID()); err == nil && st != nil && st.TotalCount != nil {
			sum += *st.TotalCount
			hasTotal = true
		}
	}
	if hasTotal {
		b.updatePresence(ctx, &sum)
	} else {
		b.updatePresence(ctx, nil)
	}
}

func (b *Bot) onGuildChannelUpdate(e *events.GuildChannelUpdate) {
	if gmc, ok := e.Channel.(discord.GuildMessageChannel); ok {
		b.broadcaster.UpdateChannelNSFW(e.ChannelID, gmc.NSFW())
	}
}

func (b *Bot) defaultSourceID() string {
	if len(b.sources) > 0 {
		return b.sources[0].ID()
	}
	return ""
}

func (b *Bot) sourceIDs() []string {
	ids := make([]string, 0, len(b.sources))
	for _, s := range b.sources {
		ids = append(ids, s.ID())
	}
	if len(ids) == 0 {
		return nil
	}
	return slices.Clone(ids)
}

func (b *Bot) getPoller(sourceID string) *vrcitems.Poller {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pollers[sourceID]
}

func (b *Bot) onGuildJoin(e *events.GuildJoin) {
	if b.onboarding != nil {
		b.onboarding.ScheduleGuildOnboarding(e.Guild.ID, e.Guild.SystemChannelID)
	}
}

func (b *Bot) onGuildLeave(e *events.GuildLeave) {
	if b.onboarding != nil {
		b.onboarding.CancelPendingOnboarding(e.Guild.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if deleted, err := b.store.DeleteSubscriptionByGuild(ctx, e.Guild.ID.String()); err != nil {
		b.logger.Error("failed to delete subscription on GUILD_DELETE", slog.String("guild_id", e.Guild.ID.String()), slog.Any("err", err))
	} else if deleted {
		b.logger.Info("deleted subscription on GUILD_DELETE", slog.String("guild_id", e.Guild.ID.String()))
	}
}

func (b *Bot) updatePresence(ctx context.Context, total *int64) {
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client == nil {
		return
	}
	status := "BOOTH アイテムを監視中"
	if total != nil && *total >= 0 {
		status = fmt.Sprintf("%s 件のアイテムを監視中", formatComma(*total))
	}
	opt := gateway.WithCustomActivity(status)
	if client.HasShardManager() {
		// Snapshot shard IDs before calling SetPresenceForShard to avoid disgo ShardManager.Shards() self-deadlock.
		var shardIDs []int
		for shard := range client.ShardManager.Shards() {
			shardIDs = append(shardIDs, shard.ShardID())
		}
		for _, id := range shardIDs {
			_ = client.SetPresenceForShard(ctx, id, opt, gateway.WithOnlineStatus(discord.OnlineStatusOnline))
		}
		return
	}
	_ = client.SetPresence(ctx, opt, gateway.WithOnlineStatus(discord.OnlineStatusOnline))
}
