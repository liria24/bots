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

	maxItemImages             = 10
	maxCardsPerV2Message      = 3
	maxV2ComponentsPerMessage = 40
	maxV2TextRunesPerMessage  = 3600

	accentColorFree        = 0x22C55E
	accentColorSale        = 0xF59E0B
	accentColorNSFWCaution = 0xEC4899
)

var saleKeywordPattern = regexp.MustCompile(`(?i)(セール|sale|割引|期間限定価格|\d+\s*%\s*off)`)

// MessageRenderer renders catalog items into Discord messages for delivery by Broadcaster.
type MessageRenderer interface {
	RenderItemMessages(source ItemSource, items []CatalogItem, channelIsNSFW bool, imageMode string, emojis *appemoji.Registry) []discord.MessageCreate
}

type v2MessageRenderer struct{}

func (v2MessageRenderer) RenderItemMessages(source ItemSource, items []CatalogItem, channelIsNSFW bool, imageMode string, emojis *appemoji.Registry) []discord.MessageCreate {
	return BuildItemV2Messages(source, items, channelIsNSFW, imageMode, emojis)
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
	title := cmp.Or(strings.TrimSpace(item.Title), "タイトル不明")
	fmt.Fprintf(&header, "### %s", clampTextRunes(title, 180))

	price := cmp.Or(clampTextRunes(strings.TrimSpace(item.Price), 40), "価格不明")
	shop := cmp.Or(clampTextRunes(strings.TrimSpace(item.ShopName), 80), "Unknown")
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

	effectiveMode := cmp.Or(imageMode, ImageModeSafe)
	shopAvatarURL := strings.TrimSpace(item.ShopAvatarURL)
	showShopAvatar := isHTTPURL(shopAvatarURL) &&
		effectiveMode != ImageModeTextOnly &&
		(channelIsNSFW || effectiveMode == ImageModeAlways || !isCaution)

	if showShopAvatar {
		thumb := discord.NewThumbnail(shopAvatarURL).
			WithSize(discord.ThumbnailSizeSmall).
			WithDescription(clampTextRunes(shop, 100))
		sub = append(sub, discord.NewSection(discord.NewTextDisplay(headerStr)).WithAccessory(thumb))
		compCount += 3 // Section + TextDisplay + Thumbnail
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
		}
		sub = append(sub, discord.NewMediaGallery(galleryItems...))
		compCount++ // MediaGallery counts as 1 component
	} else if suppressedReason == "nsfw_caution" {
		note := "-# ※ 安全保護のため画像を非表示にしています（年齢制限チャンネルまたは /mode で変更可）"
		sub = append(sub, discord.NewTextDisplay(note))
		compCount++
		textRunes += utf8.RuneCountInString(note)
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

func clampTextRunes(s string, maxRunes int) string {
	return textutil.ClampRunes(s, maxRunes)
}
