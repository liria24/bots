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
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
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
		bot.WithEventListenerFunc(b.onReady),
		bot.WithEventListenerFunc(b.onGuildJoin),
		bot.WithEventListenerFunc(b.handleCommand),
	)
	if err != nil {
		return fmt.Errorf("liria disgo.New: %w", err)
	}

	b.mu.Lock()
	b.client = client
	b.mu.Unlock()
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

	for g := range e.Client().Caches.Guilds() {
		b.guard.EnforceGuildMembership(ctx, e.Client().Rest, g.ID)
	}

	if latest, err := b.store.LatestBotStatus(ctx, "liria"); err == nil && latest != nil {
		if err := b.applyPresence(ctx, e.Client(), latest.Message, latest.ActivityType); err != nil {
			b.logger.Warn("failed to restore saved bot status", slog.Any("err", err))
		}
	}
}

func (b *Bot) onGuildJoin(e *events.GuildJoin) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b.guard.EnforceGuildMembership(ctx, e.Client().Rest, e.Guild.ID)
}
