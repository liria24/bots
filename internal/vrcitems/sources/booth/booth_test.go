package booth

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/liria24/bots/internal/vrcitems"
)

const sampleBoothHTML = `<!DOCTYPE html>
<html>
<body>
  <div><b>対象商品 123,456 件</b></div>
  <ul>
    <li class="item-card" data-product-id="600001">
      <div class="item-card__thumbnail">
        <a class="item-card__thumbnail-image" data-original="https://booth.pximg.net/c/300x300/item1.jpg" href="/ja/items/600001"></a>
      </div>
      <div class="item-card__title">
        <a class="item-card__title-anchor--multiline" href="https://booth.pm/ja/items/600001">VRChat向けオリジナルアバター</a>
      </div>
      <div class="price u-tpg-caption2 text-primary400">¥ 3,500〜</div>
      <a class="item-card__shop-name-anchor" href="https://example-shop.booth.pm/">
        <div class="item-card__shop-name">Example Shop</div>
      </a>
    </li>
    <li class="item-card" data-product-id="600002">
      <div class="item-card__thumbnail">
        <div class="js-thumbnail-image" style="background-image: url('https://booth.pximg.net/c/300x300/item2.png')"></div>
      </div>
      <div class="item-card__title">
        <a class="item-card__title-anchor" href="/ja/items/600002">無料シェーダーセット</a>
      </div>
      <div class="price">¥ 0</div>
      <a class="item-card__shop-name-anchor" href="https://free-lab.booth.pm/">
        <div class="item-card__shop-name">Free Lab</div>
      </a>
    </li>
    <li class="item-card" data-product-id="600003">
      <div class="item-card__badge item-card__badge--adult">R-18</div>
      <div class="item-card__thumbnail">
        <img class="item-card__thumbnail-image" src="" />
      </div>
      <div class="item-card__title">
        <a class="item-card__title-anchor" href="/ja/items/600003">No Image Adult Item</a>
      </div>
      <div class="price">¥ 500</div>
      <a class="item-card__shop-name-anchor" href="https://shop3.booth.pm/">
        <div class="item-card__shop-name">Shop3</div>
      </a>
    </li>
    <li class="item-card" data-product-id="600001">
      <div class="item-card__title">
        <a class="item-card__title-anchor" href="/ja/items/600001">Duplicate Card</a>
      </div>
    </li>
  </ul>
</body>
</html>`

func TestBoothGzipStreamingParser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("expected Accept-Encoding: gzip, got %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = gz.Write([]byte(sampleBoothHTML))
		_ = gz.Close()
	}))
	defer srv.Close()

	now := time.Unix(1750000000, 0).UTC()
	src := NewSource(WithBaseURL(srv.URL), WithClock(func() time.Time { return now }))

	res, err := src.FetchPage(context.Background(), 1)
	if err != nil {
		t.Fatalf("FetchPage: %v", err)
	}
	if res.TotalCount == nil || *res.TotalCount != 123456 {
		t.Fatalf("expected totalCount 123456, got %v", res.TotalCount)
	}
	if len(res.Items) != 3 {
		t.Fatalf("expected 3 deduplicated items, got %d: %+v", len(res.Items), res.Items)
	}

	i1 := res.Items[0]
	if i1.ExternalID != "600001" || i1.Price != "¥ 3,500〜" || i1.ShopID != "example-shop" ||
		i1.ThumbnailURL != "https://booth.pximg.net/c/300x300/item1.jpg" {
		t.Fatalf("unexpected item 1: %+v", i1)
	}

	i2 := res.Items[1]
	if i2.ExternalID != "600002" || i2.Price != "¥ 0" || i2.URL != srv.URL+"/ja/items/600002" ||
		i2.ThumbnailURL != "https://booth.pximg.net/c/300x300/item2.png" {
		t.Fatalf("unexpected item 2: %+v", i2)
	}

	i3 := res.Items[2]
	if !i3.IsAdult || i3.ThumbnailURL != "" {
		t.Fatalf("expected item 3 adult=true and empty thumbnailURL, got %+v", i3)
	}
}

func TestBoothZeroResultsSilentFailureInput(t *testing.T) {
	res, err := ParseStream(bytes.NewBufferString("<html><body><p>Cloudflare challenge</p></body></html>"), DefaultBaseURL, time.Now())
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if len(res.Items) != 0 {
		t.Fatalf("expected 0 items, got %d", len(res.Items))
	}
}

func TestBoothShortTitlesOmittedTagsAndSafeURLs(t *testing.T) {
	htmlInput := `<!DOCTYPE html>
<html><body><ul>
  <li class="item-card" data-product-id="700001" data-product-price="5000">
    <div class="badge-wrapper">
      <div class="item-card__category"><a class="item-card__category-anchor" href="https://booth.pm/ja/browse/3D">3D衣装</a></div>
      <div class="item-card__badge item-card__badge--sale">50%OFF</div>
      <div class="item-card__thumbnail">
        <a class="item-card__thumbnail-image" data-original="https://booth.pximg.net/c/300x300/a.jpg"></a>
        <a class="item-card__thumbnail-image !hidden" data-original="https://booth.pximg.net/c/300x300/b.jpg"></a>
      </div>
      <div class="item-card__title">
        <a class="item-card__title-anchor" href="/ja/items/700001">桔梗</a>
      </div>
      <div class="price">¥ 5,000
      <!-- omitted closing div for .price and .badge-wrapper! -->
  </li>
  <li class="item-card" data-product-id="700002" data-product-price="0">
    <div class="item-card__title">
      <a class="item-card__title-anchor" href="/ja/items/700002">森羅</a>
    </div>
    <div class="price">¥ 0</div>
    <a class="item-card__shop-name-anchor" href="https://shop2.booth.pm/">
      <img class="user-avatar" src="https://booth.pximg.net/c/48x48/shop2.jpg" />
      <div class="item-card__shop-name">Shop2</div>
    </a>
  </li>
  <li class="item-card" data-product-id="700003">
    <div class="item-card__title">
      <a class="item-card__title-anchor" href="javascript:alert(1)">Evil Link</a>
    </div>
  </li>
</ul></body></html>`

	res, err := ParseStream(bytes.NewBufferString(htmlInput), DefaultBaseURL, time.Now().UTC())
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 valid items (1-2 char titles preserved, javascript URL rejected), got %d: %+v", len(res.Items), res.Items)
	}
	if res.Items[0].Title != "桔梗" || res.Items[0].IsAdult || !res.Items[0].IsOnSale || res.Items[0].Category != "3D衣装" ||
		res.Items[0].PriceJPY == nil || *res.Items[0].PriceJPY != 5000 || len(res.Items[0].ImageURLs) != 2 {
		t.Fatalf("unexpected item 0: %+v", res.Items[0])
	}
	if res.Items[1].ExternalID != "700002" || res.Items[1].Title != "森羅" ||
		res.Items[1].PriceJPY == nil || *res.Items[1].PriceJPY != 0 ||
		res.Items[1].ShopAvatarURL != "https://booth.pximg.net/c/48x48/shop2.jpg" {
		t.Fatalf("omitted closing tags in item 1 broke item 2 parsing: %+v", res.Items[1])
	}
}

func TestBoothEnrichItemAndGracefulFallback(t *testing.T) {
	detailJSON := `{
		"id": 999,
		"name": "【3D衣装】サイバーストリートジャケット フルタイトル",
		"price": "¥ 2,500",
		"description": "詳細説明テキスト\r\n\r\n\r\n対応アバター: マヌカ・桔梗",
		"is_adult": false,
		"category": {"name": "3D衣装"},
		"images": [
			{"original": "https://booth.pximg.net/item/1.jpg", "resized": "https://booth.pximg.net/c/72x72/1.jpg"},
			{"original": "https://booth.pximg.net/item/2.jpg", "resized": "https://booth.pximg.net/c/72x72/2.jpg"},
			{"original": "https://booth.pximg.net/item/3.jpg", "resized": "https://booth.pximg.net/c/72x72/3.jpg"}
		],
		"tags": [{"name": "VRChat"}, {"name": "衣装"}, {"name": "マヌカ"}],
		"variations": [
			{"name": "通常版", "price": 2500, "status": "addable_to_cart"},
			{"name": "フルセット", "price": 3800, "status": "addable_to_cart"}
		],
		"shop": {
			"name": "Example Atelier",
			"subdomain": "example-atelier",
			"url": "https://example-atelier.booth.pm/",
			"thumbnail_url": "https://booth.pximg.net/shop.jpg"
		}
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ja/items/999.json":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(detailJSON))
			_ = gz.Close()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	src := NewSource(WithBaseURL(srv.URL))
	base := src.ID()
	baseItem := srcTestBaseItem(base, "999")
	baseItem.ShopAvatarURL = "https://booth.pximg.net/c/48x48/old-avatar.jpg"
	item, err := src.EnrichItem(context.Background(), baseItem)
	if err != nil {
		t.Fatalf("EnrichItem: %v", err)
	}
	if item.Category != "3D衣装" || len(item.ImageURLs) != 3 || len(item.Tags) != 3 || len(item.Variations) != 2 ||
		item.Variations[1].Price != "¥ 3,800" || item.ShopName != "Example Atelier" || item.PriceJPY == nil || *item.PriceJPY != 2500 {
		t.Fatalf("unexpected enriched item: %+v", item)
	}
	if item.ShopAvatarURL != "https://booth.pximg.net/shop.jpg" {
		t.Fatalf("expected ShopAvatarURL upgraded from detail JSON, got %q", item.ShopAvatarURL)
	}
	if item.ThumbnailURL != "https://booth.pximg.net/item/1.jpg" {
		t.Fatalf("expected ThumbnailURL synced to first original image, got %q", item.ThumbnailURL)
	}

	orig := srcTestBaseItem(base, "404")
	orig.Title = "Original Title"
	fallback, err := src.EnrichItem(context.Background(), orig)
	if err == nil || fallback.Title != "Original Title" {
		t.Fatalf("expected error + original item preserved on 404, got item=%+v err=%v", fallback, err)
	}
}

func srcTestBaseItem(sourceID, externalID string) vrcitems.CatalogItem {
	return vrcitems.CatalogItem{
		SourceID:   sourceID,
		ExternalID: externalID,
		Title:      "Short",
		URL:        "https://booth.pm/ja/items/" + externalID,
	}
}

func TestCheckBoothRedirect(t *testing.T) {
	allowed := []string{
		"https://booth.pm/ja/items/1",
		"https://example-shop.booth.pm/items/1",
	}
	for _, raw := range allowed {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if err := checkBoothRedirect(req, []*http.Request{{}}); err != nil {
			t.Fatalf("expected redirect allowed for %q, got %v", raw, err)
		}
	}

	blocked := []string{
		"http://booth.pm/ja/items/1",
		"https://evil.example/ja/items/1",
		"https://notbooth.pm/ja/items/1",
	}
	for _, raw := range blocked {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if err := checkBoothRedirect(req, []*http.Request{{}}); err == nil {
			t.Fatalf("expected redirect blocked for %q", raw)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, "https://booth.pm/ja/items/1", nil)
	if err := checkBoothRedirect(req, make([]*http.Request, 5)); err == nil {
		t.Fatal("expected redirect blocked after 5 hops")
	}
}

func TestParseStreamCountWithNestedBoldAndUnclosedParagraph(t *testing.T) {
	nestedHTML := `<!DOCTYPE html><html><body>
		<p><b>対象商品 123,456 件</b></p>
		<ul>
			<li class="item-card" data-product-id="800001">
				<div class="item-card__title"><a class="item-card__title-anchor" href="/ja/items/800001">Nested Bold Item</a></div>
				<div class="price">` + strings.Repeat("9", 60) + `</div>
			</li>
		</ul>
	</body></html>`
	res, err := ParseStream(bytes.NewBufferString(nestedHTML), DefaultBaseURL, time.Now().UTC())
	if err != nil {
		t.Fatalf("ParseStream nested: %v", err)
	}
	if res.TotalCount == nil || *res.TotalCount != 123456 {
		t.Fatalf("expected TotalCount 123456 from <p><b>対象商品 ...</b></p>, got %v", res.TotalCount)
	}
	if len(res.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(res.Items))
	}
	if gotLen := utf8.RuneCountInString(res.Items[0].Price); gotLen > 40 {
		t.Fatalf("expected parsed price clamped to <=40 runes, got %d (%q)", gotLen, res.Items[0].Price)
	}

	unclosedHTML := `<!DOCTYPE html><html><body>
		<p>` + strings.Repeat("x", 400) + `
		<ul>
			<li class="item-card" data-product-id="800002">
				<div class="item-card__title"><a class="item-card__title-anchor" href="/ja/items/800002">After Unclosed P</a></div>
				<div class="price">¥ 500</div>
			</li>
		</ul>
	</body></html>`
	res2, err := ParseStream(bytes.NewBufferString(unclosedHTML), DefaultBaseURL, time.Now().UTC())
	if err != nil {
		t.Fatalf("ParseStream unclosed: %v", err)
	}
	if res2.TotalCount != nil {
		t.Fatalf("expected nil TotalCount after unclosed <p> without count text, got %d", *res2.TotalCount)
	}
	if len(res2.Items) != 1 || res2.Items[0].ExternalID != "800002" {
		t.Fatalf("expected item 800002 parsed cleanly after unclosed <p>, got %+v", res2.Items)
	}
}

func BenchmarkParseStream(b *testing.B) {
	data := []byte(sampleBoothHTML)
	now := time.Unix(1750000000, 0).UTC()
	for i := 0; i < b.N; i++ {
		if _, err := ParseStream(bytes.NewReader(data), DefaultBaseURL, now); err != nil {
			b.Fatal(err)
		}
	}
}
