package vrcitems

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/time/rate"
)

const (
	// CustomIDCardOpenSetup opens the guild setup card from a notification card's overflow menu.
	CustomIDCardOpenSetup = "vrcitems:card_open_setup"

	maxEmbedsPerMessage         = 10
	maxItemImages               = 10
	maxCardsPerV2Message        = 3
	maxV2ComponentsPerMessage   = 40
	maxV2TextRunesPerMessage    = 3600
	defaultBroadcastRPS         = 25.0
	defaultBroadcastWorkers     = 6
	defaultForbiddenStrikeLimit = 3
	channelNSFWCacheTTL         = 6 * time.Hour
	channelNSFWCacheLimit       = 4096

	accentColorFree        = 0x22C55E
	accentColorSale        = 0xF59E0B
	accentColorNSFWCaution = 0xEC4899
)

var saleKeywordPattern = regexp.MustCompile(`(?i)(セール|sale|割引|期間限定価格|\d+\s*%\s*off)`)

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
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sub := range jobs {
				if ctx.Err() != nil {
					return
				}
				b.sendToSubscription(ctx, client, emojis, sub, source, items, hasCaution)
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

	messages := BuildItemV2Messages(source, items, channelIsNSFW, sub.ImageMode, emojis)
	for _, msg := range messages {
		if err := b.limiter.Wait(ctx); err != nil {
			return
		}
		if _, err := client.CreateMessage(channelID, msg, rest.WithCtx(ctx)); err != nil {
			if b.purgeIfMissingTarget(ctx, sub.GuildID, sub.ChannelID, err) {
				return
			}
			if b.recordForbiddenStrikeAndMaybePurge(ctx, sub.GuildID, sub.ChannelID, err) {
				return
			}
			b.logger.Error("failed to send vrc-items v2 message",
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
	delete(b.subscribedChans, channelID)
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

// IsCardOpenSetupCustomID reports whether customID opens the guild setup card
// from a notification card's overflow menu (supports both the exact legacy ID
// and per-card suffixed IDs used in multi-card V2 batches).
func IsCardOpenSetupCustomID(customID string) bool {
	return customID == CustomIDCardOpenSetup || strings.HasPrefix(customID, CustomIDCardOpenSetup+":")
}

// BuildItemCardContainer constructs a Components V2 card Container for a single CatalogItem.
// It returns the container, the exact Discord component count, and the approximate text rune count.
func BuildItemCardContainer(
	source ItemSource,
	item CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
) (discord.ContainerComponent, int, int) {
	return buildItemCardContainer(source, item, channelIsNSFW, imageMode, emojis, 0)
}

func buildItemCardContainer(
	source ItemSource,
	item CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
	cardIndex int,
) (discord.ContainerComponent, int, int) {
	isFree := isFreeItem(item)
	isSale := isSaleItem(item)
	isCaution := IsNSFWWarning(item)

	accent := source.BrandColor()
	if accent <= 0 {
		accent = 0xFC4D50
	}
	switch {
	case isCaution:
		accent = accentColorNSFWCaution
	case isSale:
		accent = accentColorSale
	case isFree:
		accent = accentColorFree
	}

	var badges []string
	if isFree {
		badges = append(badges, emojis.Markdown(appemoji.EmojiVRCFree, "🟢")+" 無料")
	}
	if isSale {
		badges = append(badges, emojis.Markdown(appemoji.EmojiVRCSale, "🟡")+" セール")
	}
	if isCaution {
		badges = append(badges, "🔞 R-18")
	}

	var header strings.Builder
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = "タイトル不明"
	}
	fmt.Fprintf(&header, "### %s", clampTextRunes(title, 180))

	price := clampTextRunes(strings.TrimSpace(item.Price), 40)
	if price == "" {
		price = "価格不明"
	}
	shop := clampTextRunes(strings.TrimSpace(item.ShopName), 80)
	if shop == "" {
		shop = "Unknown"
	}
	fmt.Fprintf(&header, "\n**%s** ・ %s", price, shop)
	if len(badges) > 0 {
		header.WriteString(" ・ ")
		header.WriteString(strings.Join(badges, " "))
	}

	var metaParts []string
	if cat := strings.TrimSpace(item.Category); cat != "" {
		metaParts = append(metaParts, cat)
	}
	if len(item.Tags) > 0 {
		previewTags := item.Tags
		if len(previewTags) > 5 {
			previewTags = previewTags[:5]
		}
		metaParts = append(metaParts, strings.Join(previewTags, " / "))
	}
	if len(metaParts) > 0 {
		header.WriteString("\n-# ")
		header.WriteString(clampTextRunes(strings.Join(metaParts, " ・ "), 160))
	}

	headerStr := header.String()
	showImg, suppressedReason := ShouldShowImage(item, channelIsNSFW, imageMode)
	imgs := collectValidImageURLs(item, maxItemImages)

	sub := make([]discord.ContainerSubComponent, 0, 6)
	compCount := 1 // Container itself
	textRunes := utf8.RuneCountInString(headerStr)

	if showImg && len(imgs) > 0 {
		thumbSize := discord.ThumbnailSizeLargeResponsive
		if len(imgs) >= 2 {
			thumbSize = discord.ThumbnailSizeMediumResponsive
		}
		sub = append(sub, discord.NewSection(discord.NewTextDisplay(headerStr)).WithAccessory(
			discord.NewThumbnail(imgs[0]).WithSize(thumbSize),
		))
		compCount += 3 // Section + TextDisplay + Thumbnail
		if len(imgs) >= 2 {
			galleryImgs := imgs[1:]
			if len(galleryImgs) > maxItemImages {
				galleryImgs = galleryImgs[:maxItemImages]
			}
			galleryItems := make([]discord.MediaGalleryItem, 0, len(galleryImgs))
			for _, u := range galleryImgs {
				galleryItems = append(galleryItems, discord.MediaGalleryItem{
					Media: discord.UnfurledMediaItem{URL: u},
				})
			}
			sub = append(sub, discord.NewMediaGallery(galleryItems...))
			compCount++ // MediaGallery counts as 1 component
		}
	} else {
		sub = append(sub, discord.NewTextDisplay(headerStr))
		compCount++
		if suppressedReason == "nsfw_caution" {
			note := "-# ※ 安全保護のため画像を非表示にしています（NSFW チャンネルまたは /mode で変更可）"
			sub = append(sub, discord.NewTextDisplay(note))
			compCount++
			textRunes += utf8.RuneCountInString(note)
		}
	}

	if detailBody := buildItemDetailBody(item); detailBody != "" {
		sub = append(sub, discord.NewCollapsible(
			discord.NewCollapsibleItem("詳細・対応情報", discord.NewTextDisplay(detailBody)),
		))
		compCount += 2 // Collapsible + child TextDisplay (CollapsibleItem itself is not counted)
		textRunes += utf8.RuneCountInString(detailBody)
	}

	var menuGroups []discord.OverflowMenuGroup
	menuItemsCount := 0
	if isHTTPURL(item.ShopURL) && len(item.ShopURL) <= 512 {
		shopLink := discord.NewLinkMenuActionItem("ショップを見る", item.ShopURL).
			WithEmoji(discord.NewComponentEmoji("🏪")).
			WithDescription(clampTextRunes(shop, 100))
		menuGroups = append(menuGroups, discord.NewOverflowMenuGroup(shopLink).WithLabel("リンク"))
		menuItemsCount++
	}
	setupCustomID := fmt.Sprintf("%s:%d", CustomIDCardOpenSetup, cardIndex)
	setupItem := discord.NewDefaultMenuActionItem("通知設定を確認・変更", setupCustomID).
		WithEmoji(discord.NewComponentEmoji("⚙️")).
		WithDescription("通知チャンネルや画像表示モードを確認")
	menuGroups = append(menuGroups, discord.NewOverflowMenuGroup(setupItem).WithLabel("設定"))
	menuItemsCount++

	overflowMenu := discord.NewOverflowMenu(menuGroups...)
	if isHTTPURL(item.URL) && len(item.URL) <= 512 {
		linkBtn := discord.NewLinkButton(clampTextRunes(source.DisplayName()+"で開く", 80), item.URL).
			WithEmoji(emojis.ComponentEmoji(appemoji.EmojiVRCBooth, "🛍️"))
		sub = append(sub,
			discord.NewSmallSeparator(),
			discord.NewActionRow(linkBtn, overflowMenu),
		)
		compCount += 4 + menuItemsCount // Separator + ActionRow + Button + OverflowMenu + MenuActionItems
	} else {
		sub = append(sub,
			discord.NewSmallSeparator(),
			discord.NewActionRow(overflowMenu),
		)
		compCount += 3 + menuItemsCount // Separator + ActionRow + OverflowMenu + MenuActionItems
	}

	return discord.NewContainer(sub...).WithAccentColor(accent), compCount, textRunes
}

// BuildItemV2Messages packs CatalogItems into Components V2 messages while strictly respecting
// Discord's per-message 40-component and text-length limits, and suppresses push notifications.
func BuildItemV2Messages(
	source ItemSource,
	items []CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
) []discord.MessageCreate {
	if len(items) == 0 {
		return nil
	}

	type packedCard struct {
		container discord.ContainerComponent
		comps     int
		runes     int
	}
	cards := make([]packedCard, 0, len(items))
	for idx, it := range items {
		c, cnt, rn := buildItemCardContainer(source, it, channelIsNSFW, imageMode, emojis, idx)
		cards = append(cards, packedCard{container: c, comps: cnt, runes: rn})
	}

	var messages []discord.MessageCreate
	batchHeaderReserve := 0
	if len(items) > 1 {
		batchHeaderReserve = 1
	}

	i := 0
	msgIdx := 0
	for i < len(cards) {
		var batch []discord.LayoutComponent
		usedComps := batchHeaderReserve
		usedRunes := 0
		if len(items) > 1 {
			usedRunes = 40
		}

		cardsInBatch := 0
		for i < len(cards) && cardsInBatch < maxCardsPerV2Message {
			c := cards[i]
			if cardsInBatch > 0 && (usedComps+c.comps > maxV2ComponentsPerMessage || usedRunes+c.runes > maxV2TextRunesPerMessage) {
				break
			}
			batch = append(batch, c.container)
			usedComps += c.comps
			usedRunes += c.runes
			cardsInBatch++
			i++
		}

		var comps []discord.LayoutComponent
		if len(items) > 1 {
			var header string
			if msgIdx == 0 {
				header = fmt.Sprintf("## %s 新着アイテム（%d 件）", source.DisplayName(), len(items))
			} else {
				start := i - cardsInBatch + 1
				header = fmt.Sprintf("-# 続き（%d〜%d / %d 件）", start, i, len(items))
			}
			comps = append(comps, discord.NewTextDisplay(header))
		}
		comps = append(comps, batch...)
		messages = append(messages, discord.NewMessageCreateV2(comps...).AddFlags(discord.MessageFlagSuppressNotifications))
		msgIdx++
	}
	return messages
}

func isFreeItem(item CatalogItem) bool {
	if item.PriceJPY != nil {
		return *item.PriceJPY == 0
	}
	p := strings.ToLower(strings.TrimSpace(item.Price))
	p = strings.ReplaceAll(p, " ", "")
	p = strings.ReplaceAll(p, "　", "")
	p = strings.ReplaceAll(p, ",", "")
	return p == "¥0" || p == "￥0" || p == "0円" || p == "無料"
}

func isSaleItem(item CatalogItem) bool {
	if item.IsOnSale {
		return true
	}
	if saleKeywordPattern.MatchString(item.Title) {
		return true
	}
	for _, t := range item.Tags {
		if saleKeywordPattern.MatchString(t) {
			return true
		}
	}
	return false
}

func collectValidImageURLs(item CatalogItem, limit int) []string {
	var out []string
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if !isHTTPURL(u) || slices.Contains(out, u) {
			return
		}
		out = append(out, u)
	}
	if len(item.ImageURLs) > 0 {
		for _, u := range item.ImageURLs {
			add(u)
			if len(out) >= limit {
				return out
			}
		}
	}
	add(item.ThumbnailURL)
	if len(out) > limit {
		return out[:limit]
	}
	return out
}

func buildItemDetailBody(item CatalogItem) string {
	var sections []string
	if desc := strings.TrimSpace(item.Description); desc != "" {
		sections = append(sections, clampTextRunes(desc, 320))
	}
	if len(item.Variations) > 1 {
		limit := min(len(item.Variations), 8)
		var b strings.Builder
		b.WriteString("**バリエーション**\n")
		for i := 0; i < limit; i++ {
			v := item.Variations[i]
			name := strings.TrimSpace(v.Name)
			if name == "" {
				name = fmt.Sprintf("バリエーション %d", i+1)
			}
			fmt.Fprintf(&b, "• %s: %s", clampTextRunes(name, 40), v.Price)
			if i < limit-1 {
				b.WriteByte('\n')
			}
		}
		if len(item.Variations) > limit {
			fmt.Fprintf(&b, "\n-# 他 %d 件", len(item.Variations)-limit)
		}
		sections = append(sections, b.String())
	}
	if len(item.Tags) > 5 {
		sections = append(sections, "**タグ**: "+strings.Join(item.Tags, " / "))
	}
	if len(sections) == 0 {
		return ""
	}
	return clampTextRunes(strings.Join(sections, "\n\n"), 700)
}

func clampTextRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= max-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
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
