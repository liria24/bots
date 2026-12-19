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

	dictMu    sync.RWMutex
	dictCache map[string][]speech.DictRule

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
		dictCache:   make(map[string][]speech.DictRule),
	}
}

// Name returns the supervisor module name.
func (b *Bot) Name() string { return "tts" }

// ShutdownPriority places tts voice session teardown in the workers phase.
func (b *Bot) ShutdownPriority() int { return platform.ShutdownPriorityWorkers }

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
		bot.WithEventManagerConfigOpts(
			bot.WithAsyncEventsEnabled(),
		),
		bot.WithEventListenerFunc(b.onReady),
		bot.WithEventListenerFunc(b.onGuildReady),
		bot.WithEventListenerFunc(b.onGuildAvailable),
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
	b.pipeline.SetVoiceManager(client.VoiceManager, app.ID)
	b.pipeline.SetInspector(disgoVoiceInspector{client: client})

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

	b.enforceReadyGuilds(e.Client(), e.Guilds)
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

	if !b.pipeline.ShouldReadChannel(e.GuildID, e.ChannelID) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	cfg, err := b.store.GetTTSGuildSettings(ctx, e.GuildID.String())
	rules := b.getGuildDictRules(ctx, e.GuildID.String())
	cancel()
	if err != nil {
		cfg.StyleID = speech.DefaultStyleID
		cfg.SpeedScale = 1.0
		cfg.VolumePercent = speech.DefaultVolumePercent
		cfg.MaxChars = speech.DefaultMaxChunkRunes
	}

	if _, err := b.pipeline.EnqueueTextWithDictionary(e.GuildID, e.ChannelID, content, cfg.StyleID, cfg.SpeedScale, cfg.VolumePercent, cfg.MaxChars, rules); err != nil {
		b.logger.Warn("failed to enqueue tts text",
			slog.String("guild_id", e.GuildID.String()),
			slog.Any("err", err),
		)
	}
}

func (b *Bot) getGuildDictRules(ctx context.Context, guildID string) []speech.DictRule {
	if b.store == nil {
		return nil
	}
	b.dictMu.RLock()
	rules, ok := b.dictCache[guildID]
	b.dictMu.RUnlock()
	if ok {
		return rules
	}

	entries, err := b.store.ListTTSDictionary(ctx, guildID)
	if err != nil {
		return nil
	}
	rules = make([]speech.DictRule, 0, len(entries))
	for _, ent := range entries {
		rules = append(rules, speech.DictRule{
			Pattern: ent.Pattern,
			Reading: ent.Reading,
			IsRegex: ent.IsRegex,
		})
	}
	b.dictMu.Lock()
	b.dictCache[guildID] = rules
	b.dictMu.Unlock()
	return rules
}

func (b *Bot) invalidateGuildDict(guildID string) {
	b.dictMu.Lock()
	delete(b.dictCache, guildID)
	b.dictMu.Unlock()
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
