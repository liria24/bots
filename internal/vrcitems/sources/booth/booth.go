package booth

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/liria24/bots/internal/vrcitems"
	"golang.org/x/net/html"
)

const (
	DefaultBaseURL    = "https://booth.pm"
	vrchatItemsPath   = "/ja/items?tags%5B%5D=VRChat&sort=new"
	boothBrandColor   = 0xFC4D50
	defaultUserAgent  = "liria-bots/1.0 (+https://github.com/liria24/bots)"
	maxBoothHTMLBytes = 16 * 1024 * 1024
)

var (
	countPattern    = regexp.MustCompile(`([\d,]+)\s*件`)
	styleURLPattern = regexp.MustCompile(`url\(\s*['"]?([^'")\s]+)['"]?\s*\)`)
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
		if cur.ExternalID != "" && isValidHTTPURL(cur.URL) && utf8.RuneCountInString(cur.Title) >= 1 {
			if _, dup := seenIDs[cur.ExternalID]; !dup {
				seenIDs[cur.ExternalID] = struct{}{}
				cur.Title = truncateRunes(cur.Title, 256)
				if cur.Price == "" {
					cur.Price = "価格不明"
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
				countTagDepth++
			}

			// A new item-card <li> always closes any preceding unclosed card cleanly so omitted closing tags
			// never swallow subsequent items on the page.
			if tag == "li" && hasClass(getAttr(t.Attr, "class"), "item-card") {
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

			if hasAnyClass(classes, "item-card__thumbnail-image", "js-thumbnail-image") {
				if cur.ThumbnailURL == "" {
					cur.ThumbnailURL = extractThumbnailURL(t.Attr, parsedBase)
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
			if countTagDepth > 0 {
				countBuf.WriteString(text)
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
					if (countTagName == "b" && strings.Contains(txt, "対象商品")) ||
						(countTagName == "p" && strings.Contains(txt, "件あります")) {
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
