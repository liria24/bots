package vrcitems

import (
	"cmp"
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/text/unicode/norm"
)

const (
	ImageModeSafe     = "safe"
	ImageModeAlways   = "always"
	ImageModeTextOnly = "text_only"
)

var nsfwCautionKeywords = []string{
	"r-18",
	"r18",
	"18禁",
	"成人向け",
	"アダルト",
	"nsfw",
	"erotic",
	"hentai",
	"セクシー下着",
	"露出",
	"全裸",
	"半裸",
	"素裸",
	"丸裸",
	"裸体",
	"裸素体",
	"裸差分",
	"裸エプロン",
	"乳首",
	"局部",
	"性器",
	"おっぱい",
	"下着素体",
	"えっち",
	"エロ",
	"adult only",
	"lewd",
	"explicit",
}

// IsValidImageMode reports whether mode is a valid guild thumbnail policy.
func IsValidImageMode(mode string) bool {
	switch mode {
	case ImageModeSafe, ImageModeAlways, ImageModeTextOnly:
		return true
	default:
		return false
	}
}

// FormatImageModeLabel returns a natural Japanese short label for an image display mode.
func FormatImageModeLabel(mode string) string {
	switch mode {
	case ImageModeAlways:
		return "画像を常に表示"
	case ImageModeTextOnly:
		return "画像を表示しない"
	default:
		return "安全保護"
	}
}

// FormatImageModeSummary returns a natural Japanese description for an image display mode.
func FormatImageModeSummary(mode string) string {
	switch mode {
	case ImageModeAlways:
		return "画像を常に表示（年齢制限チャンネル向け）"
	case ImageModeTextOnly:
		return "画像を表示しない（タイトル・リンクのみ）"
	default:
		return "安全保護（R-18 等の画像は通常のチャンネルで自動非表示）"
	}
}

// EncodeImageModeShort maps an image mode to a compact 1-character code for stateless custom IDs.
func EncodeImageModeShort(mode string) string {
	switch mode {
	case ImageModeAlways:
		return "a"
	case ImageModeTextOnly:
		return "t"
	default:
		return "s"
	}
}

// DecodeImageModeShort maps a compact 1-character code back to an ImageMode constant.
func DecodeImageModeShort(code string) (string, bool) {
	switch code {
	case "s":
		return ImageModeSafe, true
	case "a":
		return ImageModeAlways, true
	case "t":
		return ImageModeTextOnly, true
	default:
		return "", false
	}
}

var nsfwCautionKeywordsCompact = func() []string {
	out := make([]string, 0, len(nsfwCautionKeywords))
	for _, kw := range nsfwCautionKeywords {
		if c := compactCautionText(normalizeCautionText(kw)); c != "" {
			out = append(out, c)
		}
	}
	return out
}()

func normalizeCautionText(s string) string {
	nfkc := norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(nfkc))
	for _, r := range nfkc {
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		switch {
		case r == 0x3000:
			b.WriteByte(' ')
		case r == '‐' || r == '‑' || r == '‒' || r == '–' || r == '—' || r == '―' || r == '−':
			b.WriteByte('-')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func compactCautionText(normalized string) string {
	var b strings.Builder
	b.Grow(len(normalized))
	for _, r := range normalized {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// IsNSFWWarning checks whether item metadata triggers the pre-moderation R-18 caution guard.
func IsNSFWWarning(item CatalogItem) bool {
	if item.IsAdult {
		return true
	}
	var haystack strings.Builder
	haystack.WriteString(normalizeCautionText(item.Title))
	haystack.WriteByte(' ')
	haystack.WriteString(normalizeCautionText(item.ShopName))
	for _, tag := range item.Tags {
		haystack.WriteByte(' ')
		haystack.WriteString(normalizeCautionText(tag))
	}
	s := haystack.String()
	for _, kw := range nsfwCautionKeywords {
		if strings.Contains(s, kw) {
			return true
		}
	}
	compact := compactCautionText(s)
	for _, kw := range nsfwCautionKeywordsCompact {
		if strings.Contains(compact, kw) {
			return true
		}
	}
	return false
}

// ShouldShowImage decides whether an item thumbnail/gallery URL may be attached to a card
// in the destination channel without violating Discord non-NSFW channel policy.
// Thumbnail URLs are never cached locally; only the external URL reference is evaluated.
func ShouldShowImage(item CatalogItem, channelIsNSFW bool, mode string) (bool, string) {
	if primaryImageURL(item) == "" {
		return false, ""
	}
	mode = cmp.Or(mode, ImageModeSafe)
	if mode == ImageModeTextOnly {
		return false, ""
	}
	if channelIsNSFW {
		return true, ""
	}
	if mode == ImageModeAlways {
		return true, ""
	}
	if IsNSFWWarning(item) {
		return false, "nsfw_caution"
	}
	return true, ""
}

func primaryImageURL(item CatalogItem) string {
	if isHTTPURL(item.ThumbnailURL) {
		return item.ThumbnailURL
	}
	for _, u := range item.ImageURLs {
		if isHTTPURL(u) {
			return u
		}
	}
	return ""
}

func isHTTPURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// SafetyFilter filters out blocked shops/items using both SQLite rules (cached in memory)
// and static seed exclusions.
type SafetyFilter struct {
	store store.VRCItemsStore

	mu           sync.RWMutex
	blockedShops map[string]struct{} // key: sourceID + ":" + shopID
	blockedItems map[string]struct{} // key: sourceID + ":" + externalID

	dynVersion atomic.Uint64
	dynLoaded  bool
	dynShops   map[string]struct{}
	dynItems   map[string]struct{}
}

// NewSafetyFilter constructs a SafetyFilter with optional static excluded shop/item pairs (`source:id`).
func NewSafetyFilter(st store.VRCItemsStore, staticBlockedShops, staticBlockedItems []string) *SafetyFilter {
	sf := &SafetyFilter{
		store:        st,
		blockedShops: make(map[string]struct{}, len(staticBlockedShops)),
		blockedItems: make(map[string]struct{}, len(staticBlockedItems)),
	}
	for _, s := range staticBlockedShops {
		if s = strings.TrimSpace(s); s != "" {
			sf.blockedShops[strings.ToLower(s)] = struct{}{}
		}
	}
	for _, it := range staticBlockedItems {
		if it = strings.TrimSpace(it); it != "" {
			sf.blockedItems[strings.ToLower(it)] = struct{}{}
		}
	}
	return sf
}

// Invalidate marks the cached dynamic blocklist stale so the next FilterItems reloads from SQLite.
// Existing maps stay intact so concurrent FilterItems calls never observe nil maps.
func (f *SafetyFilter) Invalidate() {
	if f == nil {
		return
	}
	f.dynVersion.Add(1)
	f.mu.Lock()
	f.dynLoaded = false
	f.mu.Unlock()
}

// FilterItems removes items matching shop or item blocklist entries.
func (f *SafetyFilter) FilterItems(ctx context.Context, items []CatalogItem) ([]CatalogItem, error) {
	if len(items) == 0 {
		return nil, nil
	}

	var (
		dynShops map[string]struct{}
		dynItems map[string]struct{}
	)
	if f.store != nil {
		for attempt := 0; attempt < 3; attempt++ {
			f.mu.RLock()
			if f.dynLoaded {
				dynShops = f.dynShops
				dynItems = f.dynItems
				f.mu.RUnlock()
				break
			}
			f.mu.RUnlock()

			loadVer := f.dynVersion.Load()
			entries, err := f.store.ListBlocklist(ctx, "")
			if err != nil {
				return nil, err
			}
			shops := make(map[string]struct{})
			itemSet := make(map[string]struct{})
			for _, e := range entries {
				key := strings.ToLower(e.SourceID + ":" + e.TargetID)
				switch e.Kind {
				case "shop":
					shops[key] = struct{}{}
				case "item":
					itemSet[key] = struct{}{}
				}
			}
			f.mu.Lock()
			if f.dynVersion.Load() == loadVer {
				f.dynShops = shops
				f.dynItems = itemSet
				f.dynLoaded = true
				dynShops = shops
				dynItems = itemSet
				f.mu.Unlock()
				break
			}
			f.mu.Unlock()
			// Preserve freshly loaded maps if invalidated repeatedly during reload.
			dynShops = shops
			dynItems = itemSet
		}
	}

	f.mu.RLock()
	if dynShops == nil {
		dynShops = f.dynShops
	}
	if dynItems == nil {
		dynItems = f.dynItems
	}
	f.mu.RUnlock()

	out := make([]CatalogItem, 0, len(items))
	for _, it := range items {
		itemKey := strings.ToLower(it.SourceID + ":" + it.ExternalID)
		if _, blocked := f.blockedItems[itemKey]; blocked {
			continue
		}
		if _, blocked := dynItems[itemKey]; blocked {
			continue
		}
		if it.ShopID != "" {
			shopKey := strings.ToLower(it.SourceID + ":" + it.ShopID)
			if _, blocked := f.blockedShops[shopKey]; blocked {
				continue
			}
			if _, blocked := dynShops[shopKey]; blocked {
				continue
			}
		}
		out = append(out, it)
	}
	return out, nil
}
