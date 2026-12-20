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
	store                *store.Store
	limiter              *rate.Limiter
	logger               *slog.Logger
	nowFn                func() time.Time
	nsfwTTL              time.Duration
	workers              int
	forbiddenStrikeLimit int

	clientMu sync.RWMutex
	client   DiscordMessenger

	nsfwMu    sync.RWMutex
	nsfwCache map[string]channelNSFWCacheEntry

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

// NewBroadcaster creates a new Bot-token Broadcaster.
func NewBroadcaster(st *store.Store, logger *slog.Logger, opts ...BroadcasterOption) *Broadcaster {
	if logger == nil {
		logger = slog.Default()
	}
	b := &Broadcaster{
		store:                st,
		limiter:              rate.NewLimiter(rate.Limit(defaultBroadcastRPS), 5),
		logger:               logger.With(slog.String("component", "vrcitems-broadcaster")),
		nowFn:                time.Now,
		nsfwTTL:              channelNSFWCacheTTL,
		workers:              defaultBroadcastWorkers,
		forbiddenStrikeLimit: defaultForbiddenStrikeLimit,
		nsfwCache:            make(map[string]channelNSFWCacheEntry),
		forbiddenStrikes:     make(map[string]int),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// UpdateChannelNSFW refreshes the cached NSFW flag for channelID (e.g. from GUILD_CHANNEL_UPDATE).
func (b *Broadcaster) UpdateChannelNSFW(channelID snowflake.ID, isNSFW bool) {
	if channelID == 0 {
		return
	}
	key := channelID.String()
	now := b.nowFn()
	b.nsfwMu.Lock()
	if len(b.nsfwCache) >= channelNSFWCacheLimit {
		clear(b.nsfwCache)
	}
	b.nsfwCache[key] = channelNSFWCacheEntry{
		isNSFW:    isNSFW,
		expiresAt: now.Add(b.nsfwTTL),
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

func (b *Broadcaster) getClient() DiscordMessenger {
	b.clientMu.RLock()
	c := b.client
	b.clientMu.RUnlock()
	return c
}

// Broadcast delivers items in 10-embed batches to every subscribed guild watching source.ID().
func (b *Broadcaster) Broadcast(ctx context.Context, source ItemSource, items []CatalogItem) error {
	if len(items) == 0 || b.store == nil {
		return nil
	}
	client := b.getClient()
	if client == nil {
		return errors.New("vrcitems broadcaster: discord client not ready")
	}

	subs, err := b.store.ListSubscriptions(ctx)
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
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
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sub := range jobs {
				if ctx.Err() != nil {
					return
				}
				b.sendToSubscription(ctx, client, sub, source, items, hasCaution)
			}
		}()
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

	batches := chunkItems(items, maxEmbedsPerMessage)
	for batchIdx, batch := range batches {
		if err := b.limiter.Wait(ctx); err != nil {
			return
		}

		embeds := make([]discord.Embed, 0, len(batch))
		for _, item := range batch {
			embeds = append(embeds, BuildItemEmbed(source, item, channelIsNSFW, sub.ImageMode))
		}

		var content string
		if batchIdx == 0 {
			content = fmt.Sprintf("## %s新着アイテム\nVRChatタグ付き商品が%d件追加されました！", source.DisplayName(), len(items))
		} else {
			start := batchIdx*maxEmbedsPerMessage + 1
			end := start + len(batch) - 1
			content = fmt.Sprintf("続き (%d〜%d件目)", start, end)
		}

		msg := discord.NewMessageCreate().
			WithContent(content).
			WithEmbeds(embeds...)

		if _, err := client.CreateMessage(channelID, msg, rest.WithCtx(ctx)); err != nil {
			if b.purgeIfMissingTarget(ctx, sub.GuildID, sub.ChannelID, err) {
				return
			}
			if b.recordForbiddenStrikeAndMaybePurge(ctx, sub.GuildID, sub.ChannelID, err) {
				return
			}
			b.logger.Error("failed to send vrc-items batch",
				slog.String("guild_id", sub.GuildID),
				slog.String("channel_id", sub.ChannelID),
				slog.Any("err", err),
			)
			return
		}
		b.clearForbiddenStrike(sub.ChannelID)
	}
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
		clear(b.nsfwCache)
	}
	b.nsfwCache[key] = channelNSFWCacheEntry{
		isNSFW:    isNSFW,
		expiresAt: now.Add(b.nsfwTTL),
	}
	b.nsfwMu.Unlock()
	return isNSFW, false
}

func (b *Broadcaster) purgeIfMissingTarget(ctx context.Context, guildID, channelID string, err error) bool {
	if !isMissingDiscordTargetErr(err) {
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
	if !isForbiddenDiscordErr(err) {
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
	b.nsfwMu.Unlock()
	return true
}

func isForbiddenDiscordErr(err error) bool {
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

func isMissingDiscordTargetErr(err error) bool {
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

// BuildItemEmbed builds a Discord Embed for a CatalogItem with safe thumbnail handling.
func BuildItemEmbed(source ItemSource, item CatalogItem, channelIsNSFW bool, imageMode string) discord.Embed {
	color := source.BrandColor()
	if color <= 0 {
		color = 0xFC4D50
	}
	ts := item.ScrapedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	embed := discord.NewEmbed().
		WithTitle(item.Title).
		WithURL(item.URL).
		WithColor(color).
		AddField("価格", item.Price, true).
		WithTimestamp(ts)

	if item.ShopName != "" {
		embed = embed.WithAuthor(item.ShopName, item.ShopURL, "")
	}

	showImg, suppressedReason := ShouldShowImage(item, channelIsNSFW, imageMode)
	if showImg && item.ThumbnailURL != "" {
		embed = embed.WithImage(item.ThumbnailURL)
	} else if suppressedReason == "nsfw_caution" {
		embed = embed.WithFooter("※ 安全保護のためサムネイル画像を非表示にしています（NSFWチャンネルまたは /mode で変更可）", "")
	}
	return embed
}

func chunkItems(items []CatalogItem, size int) [][]CatalogItem {
	if size <= 0 {
		size = 10
	}
	var out [][]CatalogItem
	for i := 0; i < len(items); i += size {
		end := i + size
		if end > len(items) {
			end = len(items)
		}
		out = append(out, items[i:end])
	}
	return out
}
