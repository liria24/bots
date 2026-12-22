package booth

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/liria24/bots/internal/vrcitems"
	"golang.org/x/net/html"
)

const (
	DefaultBaseURL          = "https://booth.pm"
	vrchatItemsPath         = "/ja/items?tags%5B%5D=VRChat&sort=new"
	boothBrandColor         = 0xFC4D50
	defaultUserAgent        = "liria-bots/1.0 (+https://github.com/liria24/bots)"
	maxBoothHTMLBytes       = 16 * 1024 * 1024
	maxBoothDetailJSONBytes = 2 * 1024 * 1024
	maxItemImages           = 10
	maxItemTags             = 15
	maxItemVariations       = 10
	maxDescriptionRunes     = 800
)

var (
	countPattern    = regexp.MustCompile(`([\d,]+)\s*件`)
	styleURLPattern = regexp.MustCompile(`url\(\s*['"]?([^'")\s]+)['"]?\s*\)`)
	priceNumPattern = regexp.MustCompile(`[\d,]+`)
	saleOffPattern  = regexp.MustCompile(`(?i)\d+\s*%\s*off`)
)

// Source implements vrcitems.ItemSource for BOOTH VRChat new items using Zero-DOM html.Tokenizer
// streamed directly from gzip responses.
type Source struct {
	baseURL    string
	httpClient *http.Client
	nowFn      func() time.Time
}

// Option configures a BOOTH Source.
type Option func(*Source)

// WithBaseURL overrides the BOOTH base URL (primarily for tests).
func WithBaseURL(baseURL string) Option {
	return func(s *Source) {
		if strings.TrimSpace(baseURL) != "" {
			s.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
		}
	}
}

// WithHTTPClient sets a custom HTTP client.
func WithHTTPClient(client *http.Client) Option {
	return func(s *Source) {
		if client != nil {
			s.httpClient = client
		}
	}
}

// WithClock overrides time.Now for deterministic tests.
func WithClock(nowFn func() time.Time) Option {
	return func(s *Source) {
		if nowFn != nil {
			s.nowFn = nowFn
		}
	}
}

// NewSource creates a BOOTH VRChat catalog source.
func NewSource(opts ...Option) *Source {
	tr := &http.Transport{
		DisableCompression: true, // Handle gzip explicitly so we stream directly via gzip.Reader.
		IdleConnTimeout:    30 * time.Second,
	}
	s := &Source{
		baseURL: DefaultBaseURL,
		httpClient: &http.Client{
			Timeout:       20 * time.Second,
			Transport:     tr,
			CheckRedirect: checkBoothRedirect,
		},
		nowFn: time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func checkBoothRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("booth redirect limit exceeded (%d)", len(via))
	}
	if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("booth redirect blocked: non-https scheme")
	}
	host := strings.ToLower(req.URL.Hostname())
	if host != "booth.pm" && !strings.HasSuffix(host, ".booth.pm") {
		return fmt.Errorf("booth redirect blocked: unexpected host %q", host)
	}
	return nil
}

func (s *Source) ID() string          { return "booth" }
func (s *Source) DisplayName() string { return "BOOTH" }
func (s *Source) BrandColor() int     { return boothBrandColor }

// FetchPage fetches page (1-based) and parses BOOTH item cards via streaming html.Tokenizer.
func (s *Source) FetchPage(ctx context.Context, page int) (vrcitems.FetchPageResult, error) {
	if page < 1 {
		page = 1
	}
	targetURL := s.baseURL + vrchatItemsPath
	if page > 1 {
		targetURL = fmt.Sprintf("%s&page=%d", targetURL, page)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return vrcitems.FetchPageResult{}, fmt.Errorf("booth build request: %w", err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Accept-Language", "ja,en;q=0.8")
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return vrcitems.FetchPageResult{}, fmt.Errorf("booth http get: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return vrcitems.FetchPageResult{}, fmt.Errorf("booth returned HTTP %d", resp.StatusCode)
	}

	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return vrcitems.FetchPageResult{}, fmt.Errorf("booth gzip reader: %w", err)
		}
		defer gz.Close()
		reader = gz
	}
	reader = io.LimitReader(reader, maxBoothHTMLBytes)

	return ParseStream(reader, s.baseURL, s.nowFn().UTC())
}

type boothDetailJSON struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Price       string `json:"price"`
	Description string `json:"description"`
	IsAdult     bool   `json:"is_adult"`
	URL         string `json:"url"`
	Category    *struct {
		Name string `json:"name"`
	} `json:"category"`
	Images []struct {
		Original string `json:"original"`
		Resized  string `json:"resized"`
	} `json:"images"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	Variations []struct {
		Name   *string `json:"name"`
		Price  int     `json:"price"`
		Status string  `json:"status"`
	} `json:"variations"`
	Shop *struct {
		Name         string `json:"name"`
		Subdomain    string `json:"subdomain"`
		URL          string `json:"url"`
		ThumbnailURL string `json:"thumbnail_url"`
	} `json:"shop"`
}

// EnrichItem fetches /ja/items/{id}.json to populate multi-image previews, category,
// full title, description excerpt, tags, variations, and shop avatar.
// On any error, the original listing-page CatalogItem is returned alongside the error.
func (s *Source) EnrichItem(ctx context.Context, item vrcitems.CatalogItem) (vrcitems.CatalogItem, error) {
	id := strings.TrimSpace(item.ExternalID)
	if id == "" {
		return item, nil
	}
	targetURL := s.baseURL + "/ja/items/" + url.PathEscape(id) + ".json"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return item, fmt.Errorf("booth detail build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Accept-Language", "ja,en;q=0.8")
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return item, fmt.Errorf("booth detail http get: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256*1024))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return item, fmt.Errorf("booth detail returned HTTP %d", resp.StatusCode)
	}

	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return item, fmt.Errorf("booth detail gzip reader: %w", err)
		}
		defer gz.Close()
		reader = gz
	}

	var detail boothDetailJSON
	if err := json.NewDecoder(io.LimitReader(reader, maxBoothDetailJSONBytes)).Decode(&detail); err != nil {
		return item, fmt.Errorf("booth detail decode json: %w", err)
	}

	parsedBase, baseErr := url.Parse(s.baseURL)
	if baseErr != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		parsedBase = nil
	}

	enriched := item
	if name := strings.TrimSpace(detail.Name); name != "" {
		enriched.Title = truncateRunes(name, 256)
	}
	if price := strings.TrimSpace(detail.Price); price != "" {
		enriched.Price = price
	}
	if detail.IsAdult {
		enriched.IsAdult = true
	}
	if detail.Category != nil {
		if cat := strings.TrimSpace(detail.Category.Name); cat != "" {
			enriched.Category = cat
		}
	}
	if desc := normalizeDescription(detail.Description); desc != "" {
		enriched.Description = truncateRunes(desc, maxDescriptionRunes)
	}

	if len(detail.Images) > 0 {
		var imgs []string
		for _, im := range detail.Images {
			raw := strings.TrimSpace(im.Original)
			if raw == "" {
				raw = strings.TrimSpace(im.Resized)
			}
			if raw == "" || strings.HasPrefix(raw, "data:") {
				continue
			}
			resolved := resolveBoothURLParsed(parsedBase, raw)
			if !isValidHTTPURL(resolved) || slices.Contains(imgs, resolved) {
				continue
			}
			imgs = append(imgs, resolved)
			if len(imgs) >= maxItemImages {
				break
			}
		}
		if len(imgs) > 0 {
			enriched.ImageURLs = imgs
			enriched.ThumbnailURL = imgs[0]
		}
	}

	if len(detail.Tags) > 0 {
		var tags []string
		for _, tg := range detail.Tags {
			name := strings.TrimSpace(tg.Name)
			if name == "" || slices.Contains(tags, name) {
				continue
			}
			tags = append(tags, name)
			if len(tags) >= maxItemTags {
				break
			}
		}
		if len(tags) > 0 {
			enriched.Tags = tags
		}
	}

	if len(detail.Variations) > 0 {
		vars := make([]vrcitems.ItemVariation, 0, min(len(detail.Variations), maxItemVariations))
		for _, v := range detail.Variations {
			if len(vars) >= maxItemVariations {
				break
			}
			vName := ""
			if v.Name != nil {
				vName = strings.TrimSpace(*v.Name)
			}
			vPrice := formatJPY(v.Price)
			vars = append(vars, vrcitems.ItemVariation{
				Name:   vName,
				Price:  vPrice,
				Status: strings.TrimSpace(v.Status),
			})
		}
		enriched.Variations = vars
		if enriched.PriceJPY == nil {
			minP := detail.Variations[0].Price
			for _, v := range detail.Variations[1:] {
				if v.Price < minP {
					minP = v.Price
				}
			}
			enriched.PriceJPY = &minP
		}
	}
	if enriched.PriceJPY == nil {
		enriched.PriceJPY = parseJPYPrice(enriched.Price)
	}

	if detail.Shop != nil {
		if enriched.ShopName == "" || enriched.ShopName == "Unknown" {
			if sn := strings.TrimSpace(detail.Shop.Name); sn != "" {
				enriched.ShopName = sn
			}
		}
		if enriched.ShopURL == "" {
			if su := resolveBoothURLParsed(parsedBase, detail.Shop.URL); isValidHTTPURL(su) {
				enriched.ShopURL = su
				if enriched.ShopID == "" {
					enriched.ShopID = extractShopID(su)
				}
			}
		}
		if enriched.ShopID == "" && strings.TrimSpace(detail.Shop.Subdomain) != "" {
			enriched.ShopID = strings.TrimSpace(detail.Shop.Subdomain)
		}
		if enriched.ShopAvatarURL == "" {
			if sa := resolveBoothURLParsed(parsedBase, detail.Shop.ThumbnailURL); isValidHTTPURL(sa) {
				enriched.ShopAvatarURL = sa
			}
		}
	}

	if !enriched.IsOnSale && containsSaleKeyword(enriched.Title, enriched.Tags...) {
		enriched.IsOnSale = true
	}

	return enriched, nil
}

// ParseStream extracts BOOTH VRChat items and total catalog count using a Zero-DOM streaming html.Tokenizer.
func ParseStream(r io.Reader, baseURL string, scrapedAt time.Time) (vrcitems.FetchPageResult, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	parsedBase, baseErr := url.Parse(baseURL)
	if baseErr != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		parsedBase = nil
	}

	tok := html.NewTokenizer(r)

	var (
		items      []vrcitems.CatalogItem
		seenIDs    = make(map[string]struct{})
		totalCount *int64

		// Total count tracking outside or inside page headers
		countTagDepth int
		countTagName  string
		countBuf      strings.Builder

		// Current item card state (tag stack handles omitted HTML5 closing tags safely)
		inCard        bool
		cardTags      = make([]string, 0, 16)
		cur           vrcitems.CatalogItem
		captureTarget string // "title", "price", "shop", "badge"
		captureDepth  int
		captureBuf    strings.Builder
	)

	flushCapture := func() {
		text := strings.TrimSpace(captureBuf.String())
		switch captureTarget {
		case "title":
			if text != "" && cur.Title == "" {
				cur.Title = text
			}
		case "price":
			if text != "" {
				if cur.Price == "" {
					cur.Price = text
				} else {
					cur.Price += " " + text
				}
			}
		case "shop":
			if text != "" && cur.ShopName == "" {
				cur.ShopName = text
			}
		case "badge":
			norm := normalizeBadgeText(text)
			if strings.Contains(norm, "r-18") || strings.Contains(norm, "r18") || strings.Contains(norm, "18禁") || strings.Contains(norm, "成人向け") {
				cur.IsAdult = true
			}
			if isSaleBadgeText(norm) {
				cur.IsOnSale = true
			}
		case "category":
			if text != "" && cur.Category == "" {
				cur.Category = text
			}
		}
		captureTarget = ""
		captureDepth = 0
		captureBuf.Reset()
	}

	finishCard := func() {
		if captureTarget != "" {
			flushCapture()
		}
		if cur.ShopURL != "" && !isValidHTTPURL(cur.ShopURL) {
			cur.ShopURL = ""
			cur.ShopID = ""
		}
		if cur.ThumbnailURL == "" && len(cur.ImageURLs) > 0 {
			cur.ThumbnailURL = cur.ImageURLs[0]
		}
		if cur.ExternalID != "" && isValidHTTPURL(cur.URL) && utf8.RuneCountInString(cur.Title) >= 1 {
			if _, dup := seenIDs[cur.ExternalID]; !dup {
				seenIDs[cur.ExternalID] = struct{}{}
				cur.Title = truncateRunes(cur.Title, 256)
				if cur.Price == "" {
					cur.Price = "価格不明"
				} else {
					cur.Price = truncateRunes(cur.Price, 40)
				}
				if cur.PriceJPY == nil {
					cur.PriceJPY = parseJPYPrice(cur.Price)
				}
				if !cur.IsOnSale && containsSaleKeyword(cur.Title, cur.Tags...) {
					cur.IsOnSale = true
				}
				if cur.ShopName == "" {
					cur.ShopName = "Unknown"
				}
				cur.ScrapedAt = scrapedAt
				items = append(items, cur)
			}
		}
		inCard = false
		cardTags = cardTags[:0]
		cur = vrcitems.CatalogItem{}
	}

	for {
		tt := tok.Next()
		switch tt {
		case html.ErrorToken:
			err := tok.Err()
			if err == io.EOF {
				if inCard {
					finishCard()
				}
				return vrcitems.FetchPageResult{
					Items:      items,
					TotalCount: totalCount,
				}, nil
			}
			return vrcitems.FetchPageResult{}, fmt.Errorf("booth tokenize html: %w", err)

		case html.StartTagToken, html.SelfClosingTagToken:
			t := tok.Token()
			tag := strings.ToLower(t.Data)
			isSelfClosing := tt == html.SelfClosingTagToken || isVoidElement(tag)

			// Count candidate outside/before cards
			if totalCount == nil && !inCard && countTagDepth == 0 && (tag == "b" || tag == "p") && !isSelfClosing {
				countTagDepth = 1
				countTagName = tag
				countBuf.Reset()
			} else if countTagDepth > 0 && !isSelfClosing {
				if countTagName == "p" && isCountBlockBreakTag(tag) {
					// HTML5 omitted </p>: reset count buffer when another block starts.
					countTagDepth = 0
					countTagName = ""
					countBuf.Reset()
					if tag == "p" && totalCount == nil && !inCard {
						countTagDepth = 1
						countTagName = "p"
					}
				} else {
					countTagDepth++
				}
			}

			// A new item-card <li> always closes any preceding unclosed card cleanly so omitted closing tags
			// never swallow subsequent items on the page.
			if tag == "li" && hasClass(getAttr(t.Attr, "class"), "item-card") {
				if countTagDepth > 0 {
					countTagDepth = 0
					countTagName = ""
					countBuf.Reset()
				}
				if inCard {
					finishCard()
				}
				productID := strings.TrimSpace(getAttr(t.Attr, "data-product-id"))
				if productID != "" {
					inCard = true
					cardTags = append(cardTags[:0], "li")
					cur = vrcitems.CatalogItem{
						SourceID:   "booth",
						ExternalID: productID,
					}
					if adult := strings.ToLower(strings.TrimSpace(getAttr(t.Attr, "data-product-adult"))); adult == "true" || adult == "1" {
						cur.IsAdult = true
					}
					if rawPrice := strings.TrimSpace(getAttr(t.Attr, "data-product-price")); rawPrice != "" {
						if p, err := strconv.Atoi(rawPrice); err == nil && p >= 0 {
							cur.PriceJPY = &p
						}
					}
				}
				continue
			}

			if !inCard {
				continue
			}

			if !isSelfClosing {
				cardTags = append(cardTags, tag)
			}
			depth := len(cardTags)
			classes := getAttr(t.Attr, "class")

			if hasAnyClass(classes, "item-card__badge--adult", "r18", "r18-badge", "adult-badge") {
				cur.IsAdult = true
			}
			if hasAnyClass(classes, "item-card__badge--sale", "sale", "sale-badge", "discount", "discount-badge") {
				cur.IsOnSale = true
			}

			if hasAnyClass(classes, "item-card__thumbnail-image", "js-thumbnail-image") {
				if imgURL := extractThumbnailURL(t.Attr, parsedBase); imgURL != "" {
					if cur.ThumbnailURL == "" {
						cur.ThumbnailURL = imgURL
					}
					if len(cur.ImageURLs) < maxItemImages && !slices.Contains(cur.ImageURLs, imgURL) {
						cur.ImageURLs = append(cur.ImageURLs, imgURL)
					}
				}
			}

			if tag == "img" && hasClass(classes, "user-avatar") && cur.ShopAvatarURL == "" {
				if src := strings.TrimSpace(getAttr(t.Attr, "src")); src != "" && !strings.HasPrefix(src, "data:") {
					if resolved := resolveBoothURLParsed(parsedBase, src); isValidHTTPURL(resolved) {
						cur.ShopAvatarURL = resolved
					}
				}
			}

			if !isSelfClosing {
				switch {
				case hasAnyClass(classes, "item-card__title-anchor--multiline", "item-card__title-anchor"):
					if captureTarget != "" {
						flushCapture()
					}
					if href := strings.TrimSpace(getAttr(t.Attr, "href")); href != "" {
						cur.URL = resolveBoothURLParsed(parsedBase, href)
					}
					captureTarget = "title"
					captureDepth = depth
					captureBuf.Reset()
				case hasClass(classes, "item-card__category-anchor"):
					if captureTarget != "" {
						flushCapture()
					}
					captureTarget = "category"
					captureDepth = depth
					captureBuf.Reset()
				case hasClass(classes, "price") || (hasClass(classes, "u-tpg-caption2") && hasClass(classes, "text-primary400")):
					if captureTarget != "" {
						flushCapture()
					}
					captureTarget = "price"
					captureDepth = depth
					captureBuf.Reset()
				case hasClass(classes, "item-card__shop-name-anchor"):
					if captureTarget != "" {
						flushCapture()
					}
					if href := strings.TrimSpace(getAttr(t.Attr, "href")); href != "" {
						cur.ShopURL = resolveBoothURLParsed(parsedBase, href)
						cur.ShopID = extractShopID(cur.ShopURL)
					}
				case hasClass(classes, "item-card__shop-name"):
					if captureTarget != "" {
						flushCapture()
					}
					captureTarget = "shop"
					captureDepth = depth
					captureBuf.Reset()
				case isAdultBadgeClass(classes):
					if captureTarget != "" {
						flushCapture()
					}
					captureTarget = "badge"
					captureDepth = depth
					captureBuf.Reset()
				}
			}

		case html.TextToken:
			text := tok.Token().Data
			if countTagDepth > 0 && countBuf.Len() < 256 {
				rem := 256 - countBuf.Len()
				if len(text) > rem {
					countBuf.WriteString(text[:rem])
				} else {
					countBuf.WriteString(text)
				}
			}
			if inCard && captureTarget != "" {
				captureBuf.WriteString(text)
			}

		case html.EndTagToken:
			t := tok.Token()
			tag := strings.ToLower(t.Data)
			if isVoidElement(tag) {
				continue
			}
			if countTagDepth > 0 {
				countTagDepth--
				if countTagDepth == 0 && totalCount == nil {
					txt := strings.TrimSpace(countBuf.String())
					if strings.Contains(txt, "対象商品") || strings.Contains(txt, "件あります") {
						if n := parseTotalCountText(txt); n != nil {
							totalCount = n
						}
					}
					countBuf.Reset()
					countTagName = ""
				}
			}
			if !inCard {
				continue
			}
			for i := len(cardTags) - 1; i >= 0; i-- {
				if cardTags[i] == tag {
					if captureTarget != "" && captureDepth > i {
						flushCapture()
					}
					cardTags = cardTags[:i]
					if len(cardTags) == 0 {
						finishCard()
					}
					break
				}
			}
		}
	}
}

func getAttr(attrs []html.Attribute, key string) string {
	for i := range attrs {
		if strings.EqualFold(attrs[i].Key, key) {
			return attrs[i].Val
		}
	}
	return ""
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func hasClass(classes, target string) bool {
	for i := 0; i < len(classes); {
		for i < len(classes) && isASCIISpace(classes[i]) {
			i++
		}
		start := i
		for i < len(classes) && !isASCIISpace(classes[i]) {
			i++
		}
		if start < i && classes[start:i] == target {
			return true
		}
	}
	return false
}

func hasAnyClass(classes string, targets ...string) bool {
	for i := 0; i < len(classes); {
		for i < len(classes) && isASCIISpace(classes[i]) {
			i++
		}
		start := i
		for i < len(classes) && !isASCIISpace(classes[i]) {
			i++
		}
		if start < i {
			tok := classes[start:i]
			for _, t := range targets {
				if tok == t {
					return true
				}
			}
		}
	}
	return false
}

func isVoidElement(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

func extractThumbnailURL(attrs []html.Attribute, parsedBase *url.URL) string {
	if raw := strings.TrimSpace(getAttr(attrs, "data-original")); raw != "" && !strings.HasPrefix(raw, "data:") {
		if resolved := resolveBoothURLParsed(parsedBase, raw); isValidHTTPURL(resolved) {
			return resolved
		}
	}
	if style := getAttr(attrs, "style"); style != "" {
		if m := styleURLPattern.FindStringSubmatch(style); len(m) == 2 {
			raw := strings.TrimSpace(m[1])
			if raw != "" && !strings.HasPrefix(raw, "data:") {
				if resolved := resolveBoothURLParsed(parsedBase, raw); isValidHTTPURL(resolved) {
					return resolved
				}
			}
		}
	}
	if raw := strings.TrimSpace(getAttr(attrs, "src")); raw != "" && !strings.HasPrefix(raw, "data:") {
		if resolved := resolveBoothURLParsed(parsedBase, raw); isValidHTTPURL(resolved) {
			return resolved
		}
	}
	return ""
}

func isAdultBadgeClass(classes string) bool {
	for i := 0; i < len(classes); {
		for i < len(classes) && isASCIISpace(classes[i]) {
			i++
		}
		start := i
		for i < len(classes) && !isASCIISpace(classes[i]) {
			i++
		}
		if start < i {
			f := classes[start:i]
			if strings.EqualFold(f, "badge") ||
				strings.EqualFold(f, "item-card__badge") ||
				strings.EqualFold(f, "item-card__badge--adult") ||
				strings.EqualFold(f, "adult-badge") ||
				strings.EqualFold(f, "r18") ||
				strings.EqualFold(f, "r18-badge") ||
				(len(f) > 7 && strings.EqualFold(f[:7], "badge--")) ||
				(len(f) > 7 && strings.EqualFold(f[len(f)-7:], "__badge")) {
				return true
			}
		}
	}
	return false
}

func normalizeBadgeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E:
			r -= 0xFEE0
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			b.WriteRune(r)
		case r == '‐' || r == '‑' || r == '‒' || r == '–' || r == '—' || r == '―' || r == '−':
			b.WriteByte('-')
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func resolveBoothURLParsed(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if ref.Scheme != "" {
		if !strings.EqualFold(ref.Scheme, "http") && !strings.EqualFold(ref.Scheme, "https") {
			return ""
		}
		if ref.Host == "" {
			return ""
		}
		return ref.String()
	}
	if strings.HasPrefix(raw, "//") {
		resolved := "https:" + raw
		if isValidHTTPURL(resolved) {
			return resolved
		}
		return ""
	}
	if base == nil || base.Scheme == "" || base.Host == "" {
		return ""
	}
	resolved := base.ResolveReference(ref).String()
	if !isValidHTTPURL(resolved) {
		return ""
	}
	return resolved
}

func resolveBoothURL(baseURL, raw string) string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return resolveBoothURLParsed(base, raw)
}

func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func extractShopID(shopURL string) string {
	u, err := url.Parse(shopURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasSuffix(host, ".booth.pm") && host != "booth.pm" {
		return strings.TrimSuffix(host, ".booth.pm")
	}
	return strings.Trim(u.Path, "/")
}

func parseTotalCountText(text string) *int64 {
	m := countPattern.FindStringSubmatch(text)
	if len(m) < 2 {
		return nil
	}
	digits := strings.ReplaceAll(m[1], ",", "")
	v, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= max {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func isSaleBadgeText(norm string) bool {
	return strings.Contains(norm, "セール") ||
		strings.Contains(norm, "sale") ||
		strings.Contains(norm, "割引") ||
		saleOffPattern.MatchString(norm)
}

func containsSaleKeyword(title string, tags ...string) bool {
	if isSaleBadgeText(normalizeBadgeText(title)) {
		return true
	}
	for _, t := range tags {
		if isSaleBadgeText(normalizeBadgeText(t)) {
			return true
		}
	}
	return false
}

func parseJPYPrice(raw string) *int {
	norm := normalizeBadgeText(raw)
	if strings.Contains(norm, "無料") {
		z := 0
		return &z
	}
	m := priceNumPattern.FindString(norm)
	if m == "" {
		return nil
	}
	v, err := strconv.Atoi(strings.ReplaceAll(m, ",", ""))
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

func formatJPY(price int) string {
	if price <= 0 {
		return "¥ 0"
	}
	s := strconv.Itoa(price)
	if len(s) <= 3 {
		return "¥ " + s
	}
	var b strings.Builder
	b.WriteString("¥ ")
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		b.WriteByte(',')
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func normalizeDescription(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	var out []string
	blankStreak := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			blankStreak++
			if blankStreak <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blankStreak = 0
		out = append(out, t)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func isCountBlockBreakTag(tag string) bool {
	switch tag {
	case "p", "div", "section", "ul", "ol", "li", "header", "main", "footer", "nav", "table":
		return true
	default:
		return false
	}
}
