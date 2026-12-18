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
	"github.com/liria24/bots/internal/platform/guildguard"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

const defaultStatusMessage = "Let me in with /join"

// Bot implements the private owner VC reader module (`tts`).
type Bot struct {
	token       string
	voicevoxURL string
	store       *store.Store
	guard       *guildguard.Guard
	wakeup      *speech.WakeupGate
	voicevox    *speech.VoicevoxClient
	pipeline    *speech.Pipeline
	logger      *slog.Logger

	mu      sync.Mutex
	client  *bot.Client
	healthy atomic.Bool
}

// NewBot creates a new TTS Bot module wired with Serverless WakeupGate and 48kHz Opus pipeline.
func NewBot(token, voicevoxURL string, st *store.Store, guard *guildguard.Guard, logger *slog.Logger) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	l := logger.With(slog.String("module", "tts"))
	wakeup := speech.NewWakeupGate(voicevoxURL, l)
	vv := speech.NewVoicevoxClient(voicevoxURL, wakeup, st, l)
	pipeline := speech.NewPipeline(vv, l)

	return &Bot{
		token:       token,
		voicevoxURL: voicevoxURL,
		store:       st,
		guard:       guard,
		wakeup:      wakeup,
		voicevox:    vv,
		pipeline:    pipeline,
		logger:      l,
	}
}

// Name returns the supervisor module name.
func (b *Bot) Name() string { return "tts" }

// Healthy reports whether the tts module is active.
func (b *Bot) Healthy() bool { return b.healthy.Load() }

// Start connects the tts Discord client with DAVE E2EE support (`golibdave.NewSession` when built with CGO).
func (b *Bot) Start(ctx context.Context) error {
	if b.token == "" {
		b.logger.Warn("TTS_DISCORD_TOKEN not set; tts Discord client disabled")
		b.healthy.Store(true)
		defer b.healthy.Store(false)
		<-ctx.Done()
		return nil
	}

	client, err := disgo.New(
		b.token,
		bot.WithGatewayConfigOpts(
			gateway.WithIntents(
				gateway.IntentGuilds,
				gateway.IntentGuildVoiceStates,
				gateway.IntentGuildMessages,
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
				cache.FlagMembers,
			),
		),
		bot.WithVoiceManagerConfigOpts(
			voice.WithDaveSessionCreateFunc(newDaveSessionCreateFunc(b.logger)),
		),
		bot.WithEventListenerFunc(b.onReady),
		bot.WithEventListenerFunc(b.onGuildJoin),
		bot.WithEventListenerFunc(b.handleCommand),
		bot.WithEventListenerFunc(b.onGuildVoiceStateUpdate),
		bot.WithEventListenerFunc(b.onGuildMessageCreate),
	)
	if err != nil {
		return fmt.Errorf("tts disgo.New: %w", err)
	}

	b.mu.Lock()
	b.client = client
	b.mu.Unlock()

	app, err := client.Rest.GetCurrentApplication(rest.WithCtx(ctx))
	if err != nil {
		return fmt.Errorf("tts GetCurrentApplication: %w", err)
	}
	b.pipeline.SetVoiceManager(client.VoiceManager, app.ID)

	if _, err := client.Rest.SetGlobalCommands(app.ID, buildSlashCommands(), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("tts SetGlobalCommands: %w", err)
	}

	if err := client.OpenGateway(ctx); err != nil {
		return fmt.Errorf("tts OpenGateway: %w", err)
	}

	b.healthy.Store(true)
	defer b.healthy.Store(false)

	<-ctx.Done()
	return nil
}

// Shutdown disconnects all active voice connections and closes the gateway cleanly.
func (b *Bot) Shutdown(ctx context.Context) error {
	b.healthy.Store(false)
	b.pipeline.Shutdown(ctx)

	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client != nil {
		client.Close(ctx)
	}
	return nil
}

func (b *Bot) onReady(e *events.Ready) {
	b.logger.Info("tts logged in", slog.String("user", e.User.Tag()))
	b.pipeline.SetVoiceManager(e.Client().VoiceManager, e.User.ID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for g := range e.Client().Caches.Guilds() {
		b.guard.EnforceGuildMembership(ctx, e.Client().Rest, g.ID)
	}
}

func (b *Bot) onGuildJoin(e *events.GuildJoin) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b.guard.EnforceGuildMembership(ctx, e.Client().Rest, e.Guild.ID)
}

func (b *Bot) onGuildVoiceStateUpdate(e *events.GuildVoiceStateUpdate) {
	if !b.guard.IsAllowed(e.VoiceState.GuildID) {
		return
	}
	b.pipeline.HandleVoiceStateUpdate(e.VoiceState, e.Member.User.Bot)
}

func (b *Bot) onGuildMessageCreate(e *events.GuildMessageCreate) {
	if e.Message.Author.Bot || e.Message.Author.System {
		return
	}
	if !b.guard.IsAllowed(e.GuildID) {
		return
	}
	content := strings.TrimSpace(e.Message.Content)
	if content == "" {
		return
	}
	// Ignore slash/prefix command lines if someone types old prefix hints.
	if strings.HasPrefix(content, "/") {
		return
	}

	_, monitoredTC, connected := b.pipeline.MonitoredChannels(e.GuildID)
	if !connected || monitoredTC != e.ChannelID {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	cfg, err := b.store.GetTTSGuildSettings(ctx, e.GuildID.String())
	cancel()
	if err != nil {
		cfg.StyleID = speech.DefaultStyleID
		cfg.SpeedScale = 1.0
		cfg.VolumePercent = speech.DefaultVolumePercent
		cfg.MaxChars = speech.DefaultMaxChunkRunes
	}

	if _, err := b.pipeline.EnqueueText(e.GuildID, e.ChannelID, content, cfg.StyleID, cfg.SpeedScale, cfg.VolumePercent, cfg.MaxChars); err != nil {
		b.logger.Warn("failed to enqueue tts text",
			slog.String("guild_id", e.GuildID.String()),
			slog.Any("err", err),
		)
	}
}
