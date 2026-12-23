package vrcitems

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/textutil"
)

const (
	// CustomIDCardOpenSetup opens the guild setup card from a notification card's overflow menu.
	CustomIDCardOpenSetup = "vrcitems:card_open_setup"

	maxItemImages                 = 10
	maxDetailBodyRunes            = 700
	maxCardsPerV2Message          = 3
	maxV2ComponentsPerMessage     = 40
	maxV2TextRunesPerMessage      = 3600
	maxV2EstimatedBytesPerMessage = 7200
	maxV2SingleCardBytes          = 7000
	v2BatchHeaderReserveBytes     = 120
	v2ComponentFramingBytes       = 24
	v2UnfurledMediaBaseBytes      = 200

	accentColorFree        = 0x22C55E
	accentColorSale        = 0xF59E0B
	accentColorNSFWCaution = 0xEC4899
)

var saleKeywordPattern = regexp.MustCompile(`(?i)(セール|sale|割引|期間限定価格|\d+\s*%\s*off)`)

// MessageRenderer renders catalog items into Discord messages for delivery by Broadcaster.
type MessageRenderer interface {
	RenderItemMessages(source ItemSource, items []CatalogItem, channelIsNSFW bool, imageMode string, emojis *appemoji.Registry) []discord.MessageCreate
}

type renderedItemMessage struct {
	message discord.MessageCreate
	items   []CatalogItem
}

type renderedBatchRenderer interface {
	renderItemMessageBatches(source ItemSource, items []CatalogItem, channelIsNSFW bool, imageMode string, emojis *appemoji.Registry) []renderedItemMessage
}

type v2MessageRenderer struct{}

func (v2MessageRenderer) RenderItemMessages(source ItemSource, items []CatalogItem, channelIsNSFW bool, imageMode string, emojis *appemoji.Registry) []discord.MessageCreate {
	return BuildItemV2Messages(source, items, channelIsNSFW, imageMode, emojis)
}

func (v2MessageRenderer) renderItemMessageBatches(source ItemSource, items []CatalogItem, channelIsNSFW bool, imageMode string, emojis *appemoji.Registry) []renderedItemMessage {
	return buildItemV2MessageBatches(source, items, channelIsNSFW, imageMode, emojis)
}

type cardRenderOptions struct {
	cardIndex          int
	maxGalleryImages   int
	maxDetailBodyRunes int
	allowShopAvatar    bool
	compactHeader      bool
}

func estimateUnfurledMediaBytes(rawURL string) int {
	return 2*len(rawURL) + v2UnfurledMediaBaseBytes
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
	c, compCount, textRunes, _ := buildFittedItemCardContainer(source, item, channelIsNSFW, imageMode, emojis, 0)
	return c, compCount, textRunes
}

// BuildCompactItemV2Message builds a minimal single-item Components V2 message
// used as a last-resort fallback when Discord rejects a full card with error 40005.
func BuildCompactItemV2Message(
	source ItemSource,
	item CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
) discord.MessageCreate {
	c, _, _, _ := buildItemCardContainerWithOptions(source, item, channelIsNSFW, imageMode, emojis, cardRenderOptions{
		cardIndex:          0,
		maxGalleryImages:   1,
		maxDetailBodyRunes: 0,
		allowShopAvatar:    false,
		compactHeader:      true,
	})
	return discord.NewMessageCreateV2(c).AddFlags(discord.MessageFlagSuppressNotifications)
}

func buildFittedItemCardContainer(
	source ItemSource,
	item CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
	cardIndex int,
) (discord.ContainerComponent, int, int, int) {
	candidates := []cardRenderOptions{
		{cardIndex: cardIndex, maxGalleryImages: maxItemImages, maxDetailBodyRunes: maxDetailBodyRunes, allowShopAvatar: true},
		{cardIndex: cardIndex, maxGalleryImages: maxItemImages, maxDetailBodyRunes: 300, allowShopAvatar: true},
		{cardIndex: cardIndex, maxGalleryImages: maxItemImages, maxDetailBodyRunes: 0, allowShopAvatar: true},
		{cardIndex: cardIndex, maxGalleryImages: 4, maxDetailBodyRunes: 0, allowShopAvatar: true},
		{cardIndex: cardIndex, maxGalleryImages: 1, maxDetailBodyRunes: 0, allowShopAvatar: false, compactHeader: true},
	}
	var (
		c              discord.ContainerComponent
		compCount      int
		textRunes      int
		estimatedBytes int
	)
	for _, opts := range candidates {
		c, compCount, textRunes, estimatedBytes = buildItemCardContainerWithOptions(source, item, channelIsNSFW, imageMode, emojis, opts)
		if estimatedBytes <= maxV2SingleCardBytes {
			return c, compCount, textRunes, estimatedBytes
		}
	}
	return c, compCount, textRunes, estimatedBytes
}

func buildItemCardContainerWithOptions(
	source ItemSource,
	item CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
	opts cardRenderOptions,
) (discord.ContainerComponent, int, int, int) {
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

	titleLimit := 180
	shopLimit := 80
	if opts.compactHeader {
		titleLimit = 100
		shopLimit = 50
	}

	var header strings.Builder
	title := cmp.Or(strings.TrimSpace(item.Title), "タイトル不明")
	fmt.Fprintf(&header, "### %s", clampTextRunes(title, titleLimit))

	price := cmp.Or(clampTextRunes(strings.TrimSpace(item.Price), 40), "価格不明")
	shop := cmp.Or(clampTextRunes(strings.TrimSpace(item.ShopName), shopLimit), "Unknown")
	fmt.Fprintf(&header, "\n**%s** ・ %s", price, shop)
	if len(badges) > 0 {
		header.WriteString(" ・ ")
		header.WriteString(strings.Join(badges, " "))
	}

	if !opts.compactHeader {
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
	}

	headerStr := header.String()
	showImg, suppressedReason := ShouldShowImage(item, channelIsNSFW, imageMode)
	var imgs []string
	if opts.maxGalleryImages > 0 {
		imgs = collectValidImageURLs(item, opts.maxGalleryImages)
	}

	sub := make([]discord.ContainerSubComponent, 0, 6)
	compCount := 1 // Container itself
	textRunes := utf8.RuneCountInString(headerStr)
	estimatedBytes := len(headerStr)

	effectiveMode := cmp.Or(imageMode, ImageModeSafe)
	shopAvatarURL := strings.TrimSpace(item.ShopAvatarURL)
	showShopAvatar := opts.allowShopAvatar &&
		isHTTPURL(shopAvatarURL) &&
		effectiveMode != ImageModeTextOnly &&
		(channelIsNSFW || effectiveMode == ImageModeAlways || !isCaution)

	shopDesc := clampTextRunes(shop, 100)
	if showShopAvatar {
		thumb := discord.NewThumbnail(shopAvatarURL).
			WithSize(discord.ThumbnailSizeSmall).
			WithDescription(shopDesc)
		sub = append(sub, discord.NewSection(discord.NewTextDisplay(headerStr)).WithAccessory(thumb))
		compCount += 3 // Section + TextDisplay + Thumbnail
		textRunes += utf8.RuneCountInString(shopDesc)
		estimatedBytes += estimateUnfurledMediaBytes(shopAvatarURL) + len(shopDesc)
	} else {
		sub = append(sub, discord.NewTextDisplay(headerStr))
		compCount++
	}

	if showImg && len(imgs) > 0 {
		galleryItems := make([]discord.MediaGalleryItem, 0, len(imgs))
		for _, u := range imgs {
			galleryItems = append(galleryItems, discord.MediaGalleryItem{
				Media: discord.UnfurledMediaItem{URL: u},
			})
			estimatedBytes += estimateUnfurledMediaBytes(u)
		}
		sub = append(sub, discord.NewMediaGallery(galleryItems...))
		compCount++ // MediaGallery counts as 1 component
	} else if suppressedReason == "nsfw_caution" {
		note := "-# ※ 安全保護のため画像を非表示にしています（年齢制限チャンネルまたは /mode で変更可）"
		sub = append(sub, discord.NewTextDisplay(note))
		compCount++
		textRunes += utf8.RuneCountInString(note)
		estimatedBytes += len(note)
	}

	if detailBody := buildItemDetailBodyWithLimit(item, opts.maxDetailBodyRunes); detailBody != "" {
		const detailLabel = "詳細・対応情報"
		sub = append(sub, discord.NewCollapsible(
			discord.NewCollapsibleItem(detailLabel, discord.NewTextDisplay(detailBody)),
		))
		compCount += 2 // Collapsible + child TextDisplay (CollapsibleItem itself is not counted)
		textRunes += utf8.RuneCountInString(detailLabel) + utf8.RuneCountInString(detailBody)
		estimatedBytes += len(detailLabel) + len(detailBody)
	}

	var menuGroups []discord.OverflowMenuGroup
	menuItemsCount := 0
	if isHTTPURL(item.ShopURL) && len(item.ShopURL) <= 512 {
		const (
			shopGroupLabel = "リンク"
			shopItemLabel  = "ショップを見る"
		)
		shopLink := discord.NewLinkMenuActionItem(shopItemLabel, item.ShopURL).
			WithEmoji(discord.NewComponentEmoji("🏪")).
			WithDescription(shopDesc)
		menuGroups = append(menuGroups, discord.NewOverflowMenuGroup(shopLink).WithLabel(shopGroupLabel))
		menuItemsCount++
		textRunes += utf8.RuneCountInString(shopGroupLabel) + utf8.RuneCountInString(shopItemLabel) + utf8.RuneCountInString(shopDesc)
		estimatedBytes += len(shopGroupLabel) + len(shopItemLabel) + len(item.ShopURL) + len(shopDesc) + 16
	}
	const (
		setupGroupLabel = "設定"
		setupItemLabel  = "通知設定を確認・変更"
		setupItemDesc   = "通知チャンネルや画像表示モードを確認"
	)
	setupCustomID := fmt.Sprintf("%s:%d", CustomIDCardOpenSetup, opts.cardIndex)
	setupItem := discord.NewDefaultMenuActionItem(setupItemLabel, setupCustomID).
		WithEmoji(discord.NewComponentEmoji("⚙️")).
		WithDescription(setupItemDesc)
	menuGroups = append(menuGroups, discord.NewOverflowMenuGroup(setupItem).WithLabel(setupGroupLabel))
	menuItemsCount++
	textRunes += utf8.RuneCountInString(setupGroupLabel) + utf8.RuneCountInString(setupItemLabel) + utf8.RuneCountInString(setupItemDesc)
	estimatedBytes += len(setupGroupLabel) + len(setupItemLabel) + len(setupCustomID) + len(setupItemDesc) + 16

	overflowMenu := discord.NewOverflowMenu(menuGroups...)
	if isHTTPURL(item.URL) && len(item.URL) <= 512 {
		linkLabel := clampTextRunes(source.DisplayName()+"で開く", 80)
		linkBtn := discord.NewLinkButton(linkLabel, item.URL).
			WithEmoji(emojis.ComponentEmoji(appemoji.EmojiVRCBooth, "🛍️"))
		sub = append(sub,
			discord.NewSmallSeparator(),
			discord.NewActionRow(linkBtn, overflowMenu),
		)
		compCount += 4 + menuItemsCount // Separator + ActionRow + Button + OverflowMenu + MenuActionItems
		textRunes += utf8.RuneCountInString(linkLabel)
		estimatedBytes += len(linkLabel) + len(item.URL) + 32
	} else {
		sub = append(sub,
			discord.NewSmallSeparator(),
			discord.NewActionRow(overflowMenu),
		)
		compCount += 3 + menuItemsCount // Separator + ActionRow + OverflowMenu + MenuActionItems
	}

	estimatedBytes += compCount * v2ComponentFramingBytes
	return discord.NewContainer(sub...).WithAccentColor(accent), compCount, textRunes, estimatedBytes
}

// BuildItemV2Messages packs CatalogItems into Components V2 messages while strictly respecting
// Discord's per-message 40-component, text-length, and estimated serialized-byte limits,
// and suppresses push notifications.
func BuildItemV2Messages(
	source ItemSource,
	items []CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
) []discord.MessageCreate {
	batches := buildItemV2MessageBatches(source, items, channelIsNSFW, imageMode, emojis)
	if len(batches) == 0 {
		return nil
	}
	messages := make([]discord.MessageCreate, len(batches))
	for i, batch := range batches {
		messages[i] = batch.message
	}
	return messages
}

func buildItemV2MessageBatches(
	source ItemSource,
	items []CatalogItem,
	channelIsNSFW bool,
	imageMode string,
	emojis *appemoji.Registry,
) []renderedItemMessage {
	if len(items) == 0 {
		return nil
	}

	type packedCard struct {
		container discord.ContainerComponent
		comps     int
		runes     int
		bytes     int
	}
	cards := make([]packedCard, 0, len(items))
	for idx, it := range items {
		c, cnt, rn, estBytes := buildFittedItemCardContainer(source, it, channelIsNSFW, imageMode, emojis, idx)
		cards = append(cards, packedCard{container: c, comps: cnt, runes: rn, bytes: estBytes})
	}

	var batches []renderedItemMessage
	batchHeaderReserve := 0
	batchHeaderByteReserve := 0
	if len(items) > 1 {
		batchHeaderReserve = 1
		batchHeaderByteReserve = v2BatchHeaderReserveBytes
	}

	i := 0
	msgIdx := 0
	for i < len(cards) {
		var batch []discord.LayoutComponent
		batchStart := i
		usedComps := batchHeaderReserve
		usedRunes := 0
		usedBytes := batchHeaderByteReserve
		if len(items) > 1 {
			usedRunes = 40
		}

		cardsInBatch := 0
		for i < len(cards) && cardsInBatch < maxCardsPerV2Message {
			c := cards[i]
			if cardsInBatch > 0 && (usedComps+c.comps > maxV2ComponentsPerMessage ||
				usedRunes+c.runes > maxV2TextRunesPerMessage ||
				usedBytes+c.bytes > maxV2EstimatedBytesPerMessage) {
				break
			}
			batch = append(batch, c.container)
			usedComps += c.comps
			usedRunes += c.runes
			usedBytes += c.bytes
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
		batches = append(batches, renderedItemMessage{
			message: discord.NewMessageCreateV2(comps...).AddFlags(discord.MessageFlagSuppressNotifications),
			items:   items[batchStart:i],
		})
		msgIdx++
	}
	return batches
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
	return buildItemDetailBodyWithLimit(item, maxDetailBodyRunes)
}

func buildItemDetailBodyWithLimit(item CatalogItem, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	var sections []string
	if desc := strings.TrimSpace(item.Description); desc != "" {
		sections = append(sections, clampTextRunes(desc, min(320, maxRunes)))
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
	return clampTextRunes(strings.Join(sections, "\n\n"), maxRunes)
}

func clampTextRunes(s string, maxRunes int) string {
	return textutil.ClampRunes(s, maxRunes)
}
