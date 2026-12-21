package liria

import (
	"context"
	"fmt"
	"log/slog"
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
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/platform/store"
)

// Bot implements the private owner notification hub module (`liria`).
type Bot struct {
	token      string
	store      *store.Store
	registry   *services.Registry
	authz      *authz.Authorizer
	guard      *guildguard.Guard
	dispatcher *Dispatcher
	logger     *slog.Logger

	mu      sync.Mutex
	client  *bot.Client
	healthy atomic.Bool
}

// NewBot constructs the liria module and its underlying async Dispatcher.
func NewBot(
	token string,
	st *store.Store,
	reg *services.Registry,
	az *authz.Authorizer,
	guard *guildguard.Guard,
	logger *slog.Logger,
) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	return &Bot{
		token:      token,
		store:      st,
		registry:   reg,
		authz:      az,
		guard:      guard,
		dispatcher: NewDispatcher(st, az, logger.With(slog.String("component", "liria-dispatch")), defaultQueueCapacity),
		logger:     logger.With(slog.String("module", "liria")),
	}
}

// Name returns the supervisor module name.
func (b *Bot) Name() string { return "liria" }

// ShutdownPriority ensures liria's dispatcher and Gateway shut down after HTTP ingress and workers.
func (b *Bot) ShutdownPriority() int { return platform.ShutdownPriorityDispatcher }

// Dispatcher exposes the async notification queue for HTTP /v1/notify and system alerts.
func (b *Bot) Dispatcher() *Dispatcher { return b.dispatcher }

// Healthy reports whether the liria gateway client is active.
func (b *Bot) Healthy() bool { return b.healthy.Load() }

// Start launches the async notification dispatcher and connects the liria Discord bot.
func (b *Bot) Start(ctx context.Context) error {
	if b.token == "" {
		b.logger.Warn("LIRIA_DISCORD_TOKEN not set; liria Discord client disabled (dispatcher running)")
		b.dispatcher.Start(ctx)
		b.healthy.Store(true)
		defer b.healthy.Store(false)
		<-ctx.Done()
		return nil
	}

	client, err := disgo.New(
		b.token,
		bot.WithGatewayConfigOpts(
			gateway.WithIntents(gateway.IntentGuilds),
		),
		bot.WithCacheConfigOpts(
			cache.WithCaches(cache.FlagGuilds),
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
	)
	if err != nil {
		return fmt.Errorf("liria disgo.New: %w", err)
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
	b.dispatcher.SetClient(client.Rest)

	app, err := client.Rest.GetCurrentApplication(rest.WithCtx(ctx))
	if err != nil {
		return fmt.Errorf("liria GetCurrentApplication: %w", err)
	}
	b.authz.SyncApplication(app)

	if _, err := client.Rest.SetGlobalCommands(app.ID, buildSlashCommands(), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("liria SetGlobalCommands: %w", err)
	}

	dCtx, dCancel := context.WithCancel(ctx)
	defer dCancel()
	b.dispatcher.Start(dCtx)

	if err := client.OpenGateway(ctx); err != nil {
		return fmt.Errorf("liria OpenGateway: %w", err)
	}
	b.healthy.Store(true)
	defer b.healthy.Store(false)

	<-ctx.Done()
	return nil
}

// Shutdown drains pending notifications and closes the Discord gateway.
func (b *Bot) Shutdown(ctx context.Context) error {
	b.healthy.Store(false)
	b.dispatcher.Shutdown(ctx)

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
	b.logger.Info("liria logged in", slog.String("user", e.User.Tag()))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if app, err := e.Client().Rest.GetCurrentApplication(rest.WithCtx(ctx)); err == nil {
		b.authz.SyncApplication(app)
	}

	b.enforceReadyGuilds(e.Client(), e.Guilds)

	if latest, err := b.store.LatestBotStatus(ctx, "liria"); err == nil && latest != nil {
		if err := b.applyPresence(ctx, e.Client(), latest.Message, latest.ActivityType); err != nil {
			b.logger.Warn("failed to restore saved bot status", slog.Any("err", err))
		}
	}
}

func (b *Bot) onGuildReady(e *events.GuildReady) {
	b.enforceGuildAsync(e.Client(), e.Guild.ID)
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
