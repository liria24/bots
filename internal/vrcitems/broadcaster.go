package vrcitems

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/time/rate"
)

const (
	maxEmbedsPerMessage         = 10
	defaultBroadcastRPS         = 25.0
	defaultBroadcastWorkers     = 6
	defaultForbiddenStrikeLimit = 3
	channelNSFWCacheTTL         = 6 * time.Hour
	channelNSFWCacheLimit       = 4096
)

// DiscordMessenger abstracts Discord REST calls needed by Broadcaster.
type DiscordMessenger interface {
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
	GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error)
}

type channelNSFWCacheEntry struct {
	isNSFW    bool
	expiresAt time.Time
}

// Broadcaster delivers batched new-item Embeds exclusively via the vrc-items Bot token,
// isolating rate limits (dedicated 25 req/s limiter) and immediately purging 404/10003 targets.
type Broadcaster struct {
	store                store.VRCItemsStore
	renderer             MessageRenderer
	limiter              *rate.Limiter
	logger               *slog.Logger
	nowFn                func() time.Time
	nsfwTTL              time.Duration
	workers              int
	forbiddenStrikeLimit int

	clientMu sync.RWMutex
	client   DiscordMessenger
	emojis   *appemoji.Registry

	nsfwMu          sync.RWMutex
	nsfwCache       map[string]channelNSFWCacheEntry
	subscribedChans map[string]struct{}
	subscribedKnown bool

	strikeMu         sync.Mutex
	forbiddenStrikes map[string]int
}

// BroadcasterOption configures Broadcaster.
type BroadcasterOption func(*Broadcaster)

// WithBroadcastRate overrides the requests-per-second rate limit (default 25 req/s).
func WithBroadcastRate(rps float64) BroadcasterOption {
	return func(b *Broadcaster) {
		if rps > 0 {
			b.limiter = rate.NewLimiter(rate.Limit(rps), 5)
		}
	}
}

// WithBroadcastWorkers overrides the parallel channel delivery worker count (default 6).
func WithBroadcastWorkers(n int) BroadcasterOption {
	return func(b *Broadcaster) {
		if n > 0 {
			b.workers = n
		}
	}
}

// WithNSFWCacheTTL overrides the channel NSFW cache TTL (default 6h).
func WithNSFWCacheTTL(d time.Duration) BroadcasterOption {
	return func(b *Broadcaster) {
		if d > 0 {
			b.nsfwTTL = d
		}
	}
}

// WithForbiddenStrikeLimit overrides consecutive 403 failures before purging a subscription (default 3).
func WithForbiddenStrikeLimit(limit int) BroadcasterOption {
	return func(b *Broadcaster) {
		if limit > 0 {
			b.forbiddenStrikeLimit = limit
		}
	}
}

// WithMessageRenderer overrides the default Components V2 message renderer.
func WithMessageRenderer(r MessageRenderer) BroadcasterOption {
	return func(b *Broadcaster) {
		if r != nil {
			b.renderer = r
		}
	}
}

// NewBroadcaster creates a new Bot-token Broadcaster.
func NewBroadcaster(st store.VRCItemsStore, logger *slog.Logger, opts ...BroadcasterOption) *Broadcaster {
	if logger == nil {
		logger = slog.Default()
	}
	b := &Broadcaster{
		store:                st,
		renderer:             v2MessageRenderer{},
		limiter:              rate.NewLimiter(rate.Limit(defaultBroadcastRPS), 5),
		logger:               logger.With(slog.String("component", "vrcitems-broadcaster")),
		nowFn:                time.Now,
		nsfwTTL:              channelNSFWCacheTTL,
		workers:              defaultBroadcastWorkers,
		forbiddenStrikeLimit: defaultForbiddenStrikeLimit,
		nsfwCache:            make(map[string]channelNSFWCacheEntry),
		subscribedChans:      make(map[string]struct{}),
		forbiddenStrikes:     make(map[string]int),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// UpdateChannelNSFW refreshes the cached NSFW flag for channels already cached or
// currently subscribed (or before the first subscription sync when store is nil),
// so routine updates across unsubscribed guilds do not thrash the cache limit.
func (b *Broadcaster) UpdateChannelNSFW(channelID snowflake.ID, isNSFW bool) {
	if channelID == 0 {
		return
	}
	key := channelID.String()
	now := b.nowFn()
	b.nsfwMu.Lock()
	_, inCache := b.nsfwCache[key]
	_, inSub := b.subscribedChans[key]
	if inCache || inSub || (!b.subscribedKnown && b.store == nil) {
		if !inCache && len(b.nsfwCache) >= channelNSFWCacheLimit {
			for k, ent := range b.nsfwCache {
				if !now.Before(ent.expiresAt) {
					delete(b.nsfwCache, k)
				}
			}
			if len(b.nsfwCache) >= channelNSFWCacheLimit {
				clear(b.nsfwCache)
			}
		}
		b.nsfwCache[key] = channelNSFWCacheEntry{
			isNSFW:    isNSFW,
			expiresAt: now.Add(b.nsfwTTL),
		}
	}
	b.nsfwMu.Unlock()
}

// InvalidateChannelNSFW deletes any cached NSFW state for channelID.
func (b *Broadcaster) InvalidateChannelNSFW(channelID snowflake.ID) {
	if channelID == 0 {
		return
	}
	b.nsfwMu.Lock()
	delete(b.nsfwCache, channelID.String())
	b.nsfwMu.Unlock()
}

// SetClient attaches the vrc-items REST client.
func (b *Broadcaster) SetClient(c DiscordMessenger) {
	b.clientMu.Lock()
	b.client = c
	b.clientMu.Unlock()
}

// SetEmojis attaches the synced Application Emoji Registry used for card badges and buttons.
func (b *Broadcaster) SetEmojis(r *appemoji.Registry) {
	b.clientMu.Lock()
	b.emojis = r
	b.clientMu.Unlock()
}

func (b *Broadcaster) getClientAndEmojis() (DiscordMessenger, *appemoji.Registry) {
	b.clientMu.RLock()
	c := b.client
	e := b.emojis
	b.clientMu.RUnlock()
	return c, e
}

// Broadcast delivers items in V2 card batches to every subscribed guild watching source.ID().
func (b *Broadcaster) Broadcast(ctx context.Context, source ItemSource, items []CatalogItem) error {
	if len(items) == 0 || b.store == nil {
		return nil
	}
	client, emojis := b.getClientAndEmojis()
	if client == nil {
		return errors.New("vrcitems broadcaster: discord client not ready")
	}

	subs, err := b.store.ListSubscriptions(ctx)
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
	activeChans := make(map[string]struct{}, len(subs))
	for _, sub := range subs {
		if sub.ChannelID != "" {
			activeChans[sub.ChannelID] = struct{}{}
		}
	}
	b.nsfwMu.Lock()
	b.subscribedChans = activeChans
	b.subscribedKnown = true
	b.nsfwMu.Unlock()
	if len(subs) == 0 {
		return nil
	}

	sourceID := source.ID()
	targets := make([]store.Subscription, 0, len(subs))
	for _, sub := range subs {
		if sub.SourcesCorrupt {
			b.logger.Warn("skipping subscription with corrupt sources_json",
				slog.String("guild_id", sub.GuildID),
				slog.String("channel_id", sub.ChannelID),
			)
			continue
		}
		if len(sub.Sources) > 0 && !slices.Contains(sub.Sources, sourceID) {
			continue
		}
		targets = append(targets, sub)
	}
	if len(targets) == 0 {
		return nil
	}

	hasCaution := slices.ContainsFunc(items, IsNSFWWarning)
	workerCount := min(max(1, b.workers), len(targets))
	jobs := make(chan store.Subscription)
	var wg sync.WaitGroup
	for range workerCount {
		wg.Go(func() {
			for sub := range jobs {
				if ctx.Err() != nil {
					return
				}
				b.sendToSubscription(ctx, client, emojis, sub, source, items, hasCaution)
			}
		})
	}

	for _, sub := range targets {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return ctx.Err()
		case jobs <- sub:
		}
	}
	close(jobs)
	wg.Wait()
	return ctx.Err()
}

func (b *Broadcaster) sendToSubscription(
	ctx context.Context,
	client DiscordMessenger,
	emojis *appemoji.Registry,
	sub store.Subscription,
	source ItemSource,
	items []CatalogItem,
	hasCaution bool,
) {
	channelID, err := snowflake.Parse(sub.ChannelID)
	if err != nil {
		b.logger.Warn("purging invalid channel_id subscription", slog.String("guild_id", sub.GuildID), slog.String("channel_id", sub.ChannelID))
		_, _ = b.store.DeleteSubscriptionByGuild(ctx, sub.GuildID)
		return
	}

	channelIsNSFW := false
	if hasCaution && (sub.ImageMode == "" || sub.ImageMode == ImageModeSafe) {
		var purged bool
		channelIsNSFW, purged = b.resolveChannelNSFW(ctx, client, sub.GuildID, channelID)
		if purged {
			return
		}
	}

	var batches []renderedItemMessage
	if br, ok := b.renderer.(renderedBatchRenderer); ok {
		batches = br.renderItemMessageBatches(source, items, channelIsNSFW, sub.ImageMode, emojis)
	} else {
		messages := b.renderer.RenderItemMessages(source, items, channelIsNSFW, sub.ImageMode, emojis)
		batches = make([]renderedItemMessage, len(messages))
		for i, msg := range messages {
			batches[i] = renderedItemMessage{message: msg}
		}
	}

	for _, batch := range batches {
		err, stop := b.sendMessageWithGuards(ctx, client, sub, channelID, batch.message)
		if err == nil {
			continue
		}
		if stop {
			return
		}
		if IsPayloadTooLargeDiscordErr(err) && len(batch.items) > 0 {
			b.logger.Warn("vrc-items v2 message exceeded size limit; retrying with smaller fallback",
				slog.String("guild_id", sub.GuildID),
				slog.String("channel_id", sub.ChannelID),
				slog.Int("item_count", len(batch.items)),
				slog.Any("err", err),
			)
			if b.sendOversizedFallback(ctx, client, emojis, sub, channelID, source, batch.items, channelIsNSFW) {
				return
			}
			continue
		}
		b.logger.Error("failed to send vrc-items v2 message",
			slog.String("guild_id", sub.GuildID),
			slog.String("channel_id", sub.ChannelID),
			slog.Any("err", err),
		)
		if ctx.Err() != nil || !isDiscordClient4xxErr(err) {
			return
		}
	}
}

func (b *Broadcaster) sendMessageWithGuards(
	ctx context.Context,
	client DiscordMessenger,
	sub store.Subscription,
	channelID snowflake.ID,
	msg discord.MessageCreate,
) (error, bool) {
	if err := b.limiter.Wait(ctx); err != nil {
		return err, true
	}
	if _, err := client.CreateMessage(channelID, msg, rest.WithCtx(ctx)); err != nil {
		if b.purgeIfMissingTarget(ctx, sub.GuildID, sub.ChannelID, err) {
			return err, true
		}
		if IsForbiddenDiscordErr(err) {
			if !b.recordForbiddenStrikeAndMaybePurge(ctx, sub.GuildID, sub.ChannelID, err) {
				b.logger.Error("failed to send vrc-items v2 message",
					slog.String("guild_id", sub.GuildID),
					slog.String("channel_id", sub.ChannelID),
					slog.Any("err", err),
				)
			}
			return err, true
		}
		return err, false
	}
	b.clearForbiddenStrike(sub.ChannelID)
	return nil, false
}

func (b *Broadcaster) sendOversizedFallback(
	ctx context.Context,
	client DiscordMessenger,
	emojis *appemoji.Registry,
	sub store.Subscription,
	channelID snowflake.ID,
	source ItemSource,
	batchItems []CatalogItem,
	channelIsNSFW bool,
) bool {
	if len(batchItems) == 1 {
		item := batchItems[0]
		compactMsg := BuildCompactItemV2Message(source, item, channelIsNSFW, sub.ImageMode, emojis)
		compactErr, stop := b.sendMessageWithGuards(ctx, client, sub, channelID, compactMsg)
		if stop {
			return true
		}
		if compactErr != nil {
			b.logger.Error("failed to send vrc-items v2 fallback message",
				slog.String("guild_id", sub.GuildID),
				slog.String("channel_id", sub.ChannelID),
				slog.String("external_id", item.ExternalID),
				slog.Any("err", compactErr),
			)
			if ctx.Err() != nil || !isDiscordClient4xxErr(compactErr) {
				return true
			}
		}
		return false
	}

	for _, item := range batchItems {
		singleMsgs := BuildItemV2Messages(source, []CatalogItem{item}, channelIsNSFW, sub.ImageMode, emojis)
		if len(singleMsgs) == 0 {
			continue
		}
		itemErr, stop := b.sendMessageWithGuards(ctx, client, sub, channelID, singleMsgs[0])
		if stop {
			return true
		}
		if itemErr == nil {
			continue
		}
		if IsPayloadTooLargeDiscordErr(itemErr) {
			compactMsg := BuildCompactItemV2Message(source, item, channelIsNSFW, sub.ImageMode, emojis)
			compactErr, stop := b.sendMessageWithGuards(ctx, client, sub, channelID, compactMsg)
			if stop {
				return true
			}
			if compactErr != nil {
				b.logger.Error("failed to send vrc-items v2 fallback message",
					slog.String("guild_id", sub.GuildID),
					slog.String("channel_id", sub.ChannelID),
					slog.String("external_id", item.ExternalID),
					slog.Any("err", compactErr),
				)
				if ctx.Err() != nil || !isDiscordClient4xxErr(compactErr) {
					return true
				}
			}
			continue
		}
		b.logger.Error("failed to send vrc-items v2 fallback message",
			slog.String("guild_id", sub.GuildID),
			slog.String("channel_id", sub.ChannelID),
			slog.String("external_id", item.ExternalID),
			slog.Any("err", itemErr),
		)
		if ctx.Err() != nil || !isDiscordClient4xxErr(itemErr) {
			return true
		}
	}
	return false
}

func (b *Broadcaster) resolveChannelNSFW(ctx context.Context, client DiscordMessenger, guildID string, channelID snowflake.ID) (bool, bool) {
	key := channelID.String()
	now := b.nowFn()

	b.nsfwMu.RLock()
	ent, ok := b.nsfwCache[key]
	b.nsfwMu.RUnlock()
	if ok && now.Before(ent.expiresAt) {
		return ent.isNSFW, false
	}

	if err := b.limiter.Wait(ctx); err != nil {
		return false, false
	}

	ch, err := client.GetChannel(channelID, rest.WithCtx(ctx))
	if err != nil {
		if b.purgeIfMissingTarget(ctx, guildID, key, err) {
			return false, true
		}
		// Conservative fallback: treat channel as non-NSFW when metadata fetch transiently fails.
		return false, false
	}

	isNSFW := false
	if gmc, ok := ch.(discord.GuildMessageChannel); ok {
		isNSFW = gmc.NSFW()
	}

	b.nsfwMu.Lock()
	if len(b.nsfwCache) >= channelNSFWCacheLimit {
		for k, ent := range b.nsfwCache {
			if !now.Before(ent.expiresAt) {
				delete(b.nsfwCache, k)
			}
		}
		if len(b.nsfwCache) >= channelNSFWCacheLimit {
			clear(b.nsfwCache)
		}
	}
	b.nsfwCache[key] = channelNSFWCacheEntry{
		isNSFW:    isNSFW,
		expiresAt: now.Add(b.nsfwTTL),
	}
	b.nsfwMu.Unlock()
	return isNSFW, false
}

func (b *Broadcaster) purgeIfMissingTarget(ctx context.Context, guildID, channelID string, err error) bool {
	if !IsMissingDiscordTargetErr(err) {
		return false
	}
	b.logger.Warn("purging missing Discord target (404 / 10003 / 10004)",
		slog.String("guild_id", guildID),
		slog.String("channel_id", channelID),
		slog.Any("err", err),
	)
	if _, delErr := b.store.DeleteSubscriptionByChannel(ctx, channelID); delErr != nil {
		b.logger.Error("failed to purge subscription by channel", slog.String("channel_id", channelID), slog.Any("err", delErr))
	}
	b.nsfwMu.Lock()
	delete(b.nsfwCache, channelID)
	delete(b.subscribedChans, channelID)
	b.nsfwMu.Unlock()
	b.clearForbiddenStrike(channelID)
	return true
}

func (b *Broadcaster) clearForbiddenStrike(channelID string) {
	b.strikeMu.Lock()
	delete(b.forbiddenStrikes, channelID)
	b.strikeMu.Unlock()
}

func (b *Broadcaster) recordForbiddenStrikeAndMaybePurge(ctx context.Context, guildID, channelID string, err error) bool {
	if !IsForbiddenDiscordErr(err) {
		return false
	}
	b.strikeMu.Lock()
	b.forbiddenStrikes[channelID]++
	strikes := b.forbiddenStrikes[channelID]
	limit := b.forbiddenStrikeLimit
	if strikes >= limit {
		delete(b.forbiddenStrikes, channelID)
	}
	b.strikeMu.Unlock()

	if strikes < limit {
		b.logger.Warn("channel delivery forbidden (403); strike recorded",
			slog.String("guild_id", guildID),
			slog.String("channel_id", channelID),
			slog.Int("strikes", strikes),
			slog.Int("limit", limit),
			slog.Any("err", err),
		)
		return false
	}

	b.logger.Warn("purging channel subscription after consecutive 403 strikes",
		slog.String("guild_id", guildID),
		slog.String("channel_id", channelID),
		slog.Int("strikes", strikes),
	)
	if _, delErr := b.store.DeleteSubscriptionByChannel(ctx, channelID); delErr != nil {
		b.logger.Error("failed to purge subscription after 403 strikes", slog.String("channel_id", channelID), slog.Any("err", delErr))
	}
	b.nsfwMu.Lock()
	delete(b.nsfwCache, channelID)
	delete(b.subscribedChans, channelID)
	b.nsfwMu.Unlock()
	return true
}

// IsPayloadTooLargeDiscordErr reports whether err is a Discord HTTP 413 or error code 40005 payload-size rejection.
func IsPayloadTooLargeDiscordErr(err error) bool {
	var rErr *rest.Error
	if !errors.As(err, &rErr) {
		return false
	}
	if rErr.Response != nil && rErr.Response.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	return rErr.Code == rest.JSONErrorCodeRequestEntityTooLarge
}

func isDiscordClient4xxErr(err error) bool {
	var rErr *rest.Error
	if !errors.As(err, &rErr) || rErr.Response == nil {
		return false
	}
	return rErr.Response.StatusCode >= 400 && rErr.Response.StatusCode < 500
}

// IsForbiddenDiscordErr reports whether err is a Discord HTTP 403 or missing-permission API error.
func IsForbiddenDiscordErr(err error) bool {
	var rErr *rest.Error
	if !errors.As(err, &rErr) {
		return false
	}
	if rErr.Response != nil && rErr.Response.StatusCode == http.StatusForbidden {
		return true
	}
	switch rErr.Code {
	case rest.JSONErrorCodeMissingAccess, rest.JSONErrorCodeLackPermissionsToPerformAction:
		return true
	default:
		return false
	}
}

// IsMissingDiscordTargetErr reports whether err is a Discord HTTP 404, Unknown Channel, or Unknown Guild error.
func IsMissingDiscordTargetErr(err error) bool {
	var rErr *rest.Error
	if !errors.As(err, &rErr) {
		return false
	}
	if rErr.Response != nil && rErr.Response.StatusCode == http.StatusNotFound {
		return true
	}
	switch rErr.Code {
	case rest.JSONErrorCodeUnknownChannel, rest.JSONErrorCodeUnknownGuild:
		return true
	default:
		return false
	}
}
