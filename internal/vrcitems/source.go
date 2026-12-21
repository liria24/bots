package vrcitems

import (
	"context"
	"strings"
	"time"
)

// ItemVariation describes a purchasable variant or edition of a catalog item.
type ItemVariation struct {
	Name   string
	Price  string
	Status string
}

// CatalogItem represents a normalized marketplace item across ItemSource implementations
// (BOOTH, Jinxxy, Gumroad, Payhip, KonoStore, etc.).
type CatalogItem struct {
	SourceID      string
	ExternalID    string
	Title         string
	Price         string
	PriceJPY      *int
	IsOnSale      bool
	Category      string
	Description   string
	ShopID        string
	ShopName      string
	ShopURL       string
	ShopAvatarURL string
	URL           string
	ThumbnailURL  string
	ImageURLs     []string
	Tags          []string
	Variations    []ItemVariation
	IsAdult       bool
	ScrapedAt     time.Time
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

// ItemDetailEnricher is an optional interface implemented by ItemSources that can enrich
// newly discovered items with richer metadata (multiple images, category, tags, description,
// variations) before broadcasting.
type ItemDetailEnricher interface {
	EnrichItem(ctx context.Context, item CatalogItem) (CatalogItem, error)
}

// SourceRegistry holds ordered ItemSource implementations for multi-source polling and command wiring.
type SourceRegistry struct {
	ordered []ItemSource
	byID    map[string]ItemSource
}

// NewSourceRegistry constructs an immutable registry preserving source insertion order.
func NewSourceRegistry(sources ...ItemSource) *SourceRegistry {
	reg := &SourceRegistry{
		ordered: make([]ItemSource, 0, len(sources)),
		byID:    make(map[string]ItemSource, len(sources)),
	}
	for _, src := range sources {
		if src == nil {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(src.ID()))
		if id == "" {
			continue
		}
		if _, exists := reg.byID[id]; exists {
			continue
		}
		reg.byID[id] = src
		reg.ordered = append(reg.ordered, src)
	}
	return reg
}

// All returns all registered sources in insertion order.
func (r *SourceRegistry) All() []ItemSource {
	if r == nil || len(r.ordered) == 0 {
		return nil
	}
	out := make([]ItemSource, len(r.ordered))
	copy(out, r.ordered)
	return out
}

// IDs returns all registered source IDs in insertion order.
func (r *SourceRegistry) IDs() []string {
	if r == nil || len(r.ordered) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.ordered))
	for _, src := range r.ordered {
		out = append(out, src.ID())
	}
	return out
}

// Get looks up a registered ItemSource by case-insensitive ID.
func (r *SourceRegistry) Get(id string) (ItemSource, bool) {
	if r == nil {
		return nil, false
	}
	src, ok := r.byID[strings.ToLower(strings.TrimSpace(id))]
	return src, ok
}

// Primary returns the first registered ItemSource, or nil if the registry is empty.
func (r *SourceRegistry) Primary() ItemSource {
	if r == nil || len(r.ordered) == 0 {
		return nil
	}
	return r.ordered[0]
}
