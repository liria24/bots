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
	"github.com/liria24/bots/internal/platform"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/platform/store"
)

// Bot implements the owner notification hub module (`liria`).
type Bot struct {
	token      string
	store      *store.Store
	registry   *services.Registry
	authz      *authz.Authorizer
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
	logger *slog.Logger,
) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	var liriaStore store.LiriaStore
	if st != nil {
		liriaStore = st
	}
	return &Bot{
		token:      token,
		store:      st,
		registry:   reg,
		authz:      az,
		dispatcher: NewDispatcher(liriaStore, az, logger.With(slog.String("component", "liria-dispatch")), defaultQueueCapacity),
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
			gateway.WithCompression(gateway.CompressionZlibPayload),
			gateway.WithIntents(gateway.IntentGuilds),
		),
		bot.WithCacheConfigOpts(
			cache.WithCaches(cache.FlagGuilds),
		),
		bot.WithEventManagerConfigOpts(
			bot.WithAsyncEventsEnabled(),
		),
		bot.WithEventListenerFunc(b.onReady),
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
			b.dispatcher.SetClient(nil)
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

	if err := client.OpenGateway(ctx); err != nil {
		return fmt.Errorf("liria OpenGateway: %w", err)
	}

	dCtx, dCancel := context.WithCancel(ctx)
	b.dispatcher.Start(dCtx)
	defer func() {
		dCancel()
		sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		b.dispatcher.Shutdown(sCtx)
		sCancel()
	}()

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

	if latest, err := b.store.LatestBotStatus(ctx, "liria"); err == nil && latest != nil {
		if err := b.applyPresence(ctx, e.Client(), latest.Message, latest.ActivityType); err != nil {
			b.logger.Warn("failed to restore saved bot status", slog.Any("err", err))
		}
	}
}
