package vrcitems

import (
	"context"
	"time"
)

// CatalogItem represents a normalized marketplace item across ItemSource implementations
// (BOOTH, Jinxxy, Gumroad, Payhip, KonoStore, etc.).
type CatalogItem struct {
	SourceID     string
	ExternalID   string
	Title        string
	Price        string
	ShopID       string
	ShopName     string
	ShopURL      string
	URL          string
	ThumbnailURL string
	Tags         []string
	IsAdult      bool
	ScrapedAt    time.Time
}

// FetchPageResult contains a single page of scraped items and an optional total catalog count.
type FetchPageResult struct {
	Items      []CatalogItem
	TotalCount *int64
}

// ItemSource abstracts a marketplace feed so new providers can be plugged in uniformly.
type ItemSource interface {
	ID() string
	DisplayName() string
	BrandColor() int
	FetchPage(ctx context.Context, page int) (FetchPageResult, error)
}
