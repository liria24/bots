package vrcitems

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/sync/singleflight"
)

const (
	ModeActive   = "active"
	ModeDryRun   = "dry-run"
	ModeDisabled = "disabled"

	defaultRingCapacity       = 10000
	defaultMaxPages           = 3
	defaultTailWindow         = 10
	defaultConsecutiveKnown   = 10
	defaultSilentZeroThreshold = 3
	defaultManualCacheTTL     = 3 * time.Minute
)

// KnownRing is an O(1) bounded in-memory ring set of 64-bit FNV-1a hashes of external IDs
// for zero-disk-I/O steady-state deduplication.
type KnownRing struct {
	mu       sync.RWMutex
	capacity int
	ring     []uint64
	pos      int
	counts   map[uint64]int
}

// NewKnownRing creates a bounded 64-bit FNV-1a hash ring.
func NewKnownRing(capacity int) *KnownRing {
	if capacity <= 0 {
		capacity = defaultRingCapacity
	}
	return &KnownRing{
		capacity: capacity,
		ring:     make([]uint64, 0, capacity),
		counts:   make(map[uint64]int, capacity),
	}
}

func hashID(id string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	return h.Sum64()
}

// Contains checks whether externalID is in the ring in O(1) with zero disk I/O.
func (r *KnownRing) Contains(externalID string) bool {
	if externalID == "" {
		return false
	}
	key := hashID(externalID)
	r.mu.RLock()
	_, ok := r.counts[key]
	r.mu.RUnlock()
	return ok
}

// Add inserts externalID into the ring, evicting the oldest entry if full.
func (r *KnownRing) Add(externalID string) {
	if externalID == "" {
		return
	}
	key := hashID(externalID)
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.counts[key]; exists {
		return
	}
	if len(r.ring) < r.capacity {
		r.ring = append(r.ring, key)
		r.counts[key]++
		return
	}
	evict := r.ring[r.pos]
	if r.counts[evict] <= 1 {
		delete(r.counts, evict)
	} else {
		r.counts[evict]--
	}
	r.ring[r.pos] = key
	r.counts[key]++
	r.pos = (r.pos + 1) % r.capacity
}

// Len returns the number of unique hashes currently held in the ring.
func (r *KnownRing) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.counts)
}

// CheckSummary describes the result of a single poll cycle for a source.
type CheckSummary struct {
	SourceID             string
	FetchedCount         int
	NewCount             int
	TotalCount           *int64
	Bootstrapped         bool
	DryRun               bool
	Cached               bool
	ConsecutiveZeroCount int
	CheckedAt            time.Time
}

// BroadcasterFunc delivers newly discovered items to subscribed Discord channels.
type BroadcasterFunc func(ctx context.Context, source ItemSource, items []CatalogItem) error

// AlertFunc notifies the owner (via liria) when silent selector breakage occurs.
type AlertFunc func(ctx context.Context, sourceID string, consecutiveZeros int)

// PresenceUpdateFunc updates the bot presence when total catalog counts update.
type PresenceUpdateFunc func(ctx context.Context, totalCount int64)

// Poller runs velocity-adaptive polling with jitter, safe page traversal,
// singleflight + 3m cached manual checks, and silent selector-breakage detection.
type Poller struct {
	source   ItemSource
	store    *store.Store
	safety   *SafetyFilter
	mode     string
	ring     *KnownRing
	logger   *slog.Logger
	nowFn    func() time.Time
	jitterFn func() time.Duration

	broadcastFn BroadcasterFunc
	alertFn     AlertFunc
	presenceFn  PresenceUpdateFunc

	sf singleflight.Group

	mu                sync.Mutex
	zeroNewStreak     int
	zeroItemStreak    int
	alertedZeroStreak bool
	lastManualSummary *CheckSummary
}

// PollerOption configures a Poller.
type PollerOption func(*Poller)

func WithMode(mode string) PollerOption {
	return func(p *Poller) {
		switch mode {
		case ModeActive, ModeDryRun, ModeDisabled:
			p.mode = mode
		}
	}
}

func WithClock(nowFn func() time.Time) PollerOption {
	return func(p *Poller) {
		if nowFn != nil {
			p.nowFn = nowFn
		}
	}
}

func WithJitterFunc(fn func() time.Duration) PollerOption {
	return func(p *Poller) {
		if fn != nil {
			p.jitterFn = fn
		}
	}
}

func WithBroadcaster(fn BroadcasterFunc) PollerOption {
	return func(p *Poller) { p.broadcastFn = fn }
}

func WithAlertFunc(fn AlertFunc) PollerOption {
	return func(p *Poller) { p.alertFn = fn }
}

func WithPresenceUpdateFunc(fn PresenceUpdateFunc) PollerOption {
	return func(p *Poller) { p.presenceFn = fn }
}

// NewPoller initializes a Poller for a single ItemSource and hydrates its 64-bit hash ring from SQLite.
func NewPoller(
	ctx context.Context,
	source ItemSource,
	st *store.Store,
	safety *SafetyFilter,
	logger *slog.Logger,
	opts ...PollerOption,
) (*Poller, error) {
	if logger == nil {
		logger = slog.Default()
	}
	p := &Poller{
		source: source,
		store:  st,
		safety: safety,
		mode:   ModeActive,
		ring:   NewKnownRing(defaultRingCapacity),
		logger: logger.With(slog.String("source", source.ID())),
		nowFn:  time.Now,
		jitterFn: func() time.Duration {
			return time.Duration(rand.Int64N(46)) * time.Second
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}

	if st != nil {
		ids, err := st.LoadRecentKnownIDs(ctx, source.ID(), defaultRingCapacity)
		if err != nil {
			return nil, fmt.Errorf("hydrate known ring: %w", err)
		}
		for _, id := range ids {
			p.ring.Add(id)
		}
		if state, err := st.GetSourceState(ctx, source.ID()); err == nil && state != nil {
			p.zeroItemStreak = state.ConsecutiveZeroCount
		}
	}
	return p, nil
}

// Run executes the adaptive polling loop until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) {
	if p.mode == ModeDisabled {
		p.logger.Info("vrc-items poller disabled via VRCITEMS_MODE=disabled")
		<-ctx.Done()
		return
	}

	for {
		summary, nextWait, err := p.PollOnce(ctx)
		if err != nil {
			p.logger.Error("poll cycle failed", slog.Any("err", err), slog.Duration("next_wait", nextWait))
		} else {
			p.logger.Info("poll cycle finished",
				slog.Int("fetched", summary.FetchedCount),
				slog.Int("new", summary.NewCount),
				slog.Bool("bootstrapped", summary.Bootstrapped),
				slog.Bool("dry_run", summary.DryRun),
				slog.Duration("next_wait", nextWait),
			)
		}

		timer := time.NewTimer(nextWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// CheckNow executes a manual check protected by singleflight and a 3-minute result cache.
func (p *Poller) CheckNow(ctx context.Context) (CheckSummary, error) {
	if p.mode == ModeDisabled {
		return CheckSummary{SourceID: p.source.ID(), CheckedAt: p.nowFn().UTC()}, fmt.Errorf("vrc-items is disabled")
	}

	p.mu.Lock()
	if p.lastManualSummary != nil && p.nowFn().Sub(p.lastManualSummary.CheckedAt) < defaultManualCacheTTL {
		cached := *p.lastManualSummary
		cached.Cached = true
		p.mu.Unlock()
		return cached, nil
	}
	p.mu.Unlock()

	v, err, _ := p.sf.Do("manual-check:"+p.source.ID(), func() (any, error) {
		summary, _, err := p.PollOnce(ctx)
		if err != nil {
			return CheckSummary{}, err
		}
		p.mu.Lock()
		cp := summary
		p.lastManualSummary = &cp
		p.mu.Unlock()
		return summary, nil
	})
	if err != nil {
		return CheckSummary{}, err
	}
	return v.(CheckSummary), nil
}

// PollOnce runs one poll cycle and returns the summary and computed adaptive next delay (including jitter).
func (p *Poller) PollOnce(ctx context.Context) (CheckSummary, time.Duration, error) {
	now := p.nowFn().UTC()
	summary := CheckSummary{
		SourceID:  p.source.ID(),
		DryRun:    p.mode == ModeDryRun,
		CheckedAt: now,
	}

	page1, err := p.source.FetchPage(ctx, 1)
	if err != nil {
		return summary, p.computeInterval(0, 0, true), err
	}

	summary.TotalCount = page1.TotalCount

	// Silent selector breakage / challenge detection on HTTP 200 with 0 items.
	if len(page1.Items) == 0 {
		p.mu.Lock()
		p.zeroItemStreak++
		streak := p.zeroItemStreak
		shouldAlert := streak >= defaultSilentZeroThreshold && !p.alertedZeroStreak
		if shouldAlert {
			p.alertedZeroStreak = true
		}
		p.mu.Unlock()

		summary.ConsecutiveZeroCount = streak
		if p.store != nil && p.mode != ModeDryRun {
			_ = p.store.UpdateSourceState(ctx, store.SourceState{
				SourceID:             p.source.ID(),
				LastCheckAt:          &now,
				TotalCount:           page1.TotalCount,
				ConsecutiveZeroCount: streak,
				UpdatedAt:            now,
			})
		}
		if shouldAlert && p.alertFn != nil {
			p.alertFn(ctx, p.source.ID(), streak)
		}
		return summary, p.computeInterval(0, streak, false), nil
	}

	// Reset zero-item streak once items are parsed successfully.
	p.mu.Lock()
	p.zeroItemStreak = 0
	p.alertedZeroStreak = false
	p.mu.Unlock()

	bootstrapping := p.ring.Len() == 0
	allNew, totalFetched := p.collectNewItems(ctx, page1.Items, bootstrapping)
	summary.FetchedCount = totalFetched

	// First-run bootstrap seeds known IDs without blasting subscribers with 60 old items.
	if bootstrapping {
		summary.Bootstrapped = true
		if p.mode == ModeActive {
			if err := p.commitKnownItems(ctx, page1.Items, page1.TotalCount, now); err != nil {
				return summary, p.computeInterval(0, 0, false), err
			}
		}
		if p.presenceFn != nil && page1.TotalCount != nil && p.mode == ModeActive {
			p.presenceFn(ctx, *page1.TotalCount)
		}
		return summary, p.computeInterval(0, 0, false), nil
	}

	filtered := allNew
	if p.safety != nil {
		filtered, err = p.safety.FilterItems(ctx, allNew)
		if err != nil {
			return summary, p.computeInterval(0, 0, false), fmt.Errorf("apply safety blocklist: %w", err)
		}
	}
	summary.NewCount = len(filtered)

	if p.mode == ModeDryRun {
		p.logger.Info("dry-run detected new items (skipping broadcast and DB persistence)",
			slog.Int("new_raw", len(allNew)),
			slog.Int("new_after_filter", len(filtered)),
		)
		return summary, p.computeInterval(len(allNew), 0, false), nil
	}

	if len(filtered) > 0 && p.broadcastFn != nil {
		if err := p.broadcastFn(ctx, p.source, filtered); err != nil {
			p.logger.Error("broadcast failed; items remain unmarked so next poll can retry", slog.Any("err", err))
			return summary, p.computeInterval(len(allNew), 0, true), err
		}
	}

	// Mark ALL unseen items (including blocked items) as known so blocked items are not re-evaluated endlessly.
	if err := p.commitKnownItems(ctx, allNew, page1.TotalCount, now); err != nil {
		return summary, p.computeInterval(len(allNew), 0, false), err
	}
	if p.presenceFn != nil && page1.TotalCount != nil {
		p.presenceFn(ctx, *page1.TotalCount)
	}

	return summary, p.computeInterval(len(allNew), 0, false), nil
}

// collectNewItems scans EVERY item on page 1 without early exit, and on burst pages
// (unseen items still appearing in the tail of a full page 1) traverses up to max 3 pages,
// stopping once 10 consecutive known IDs are seen.
func (p *Poller) collectNewItems(ctx context.Context, page1Items []CatalogItem, bootstrapping bool) ([]CatalogItem, int) {
	seenInRun := make(map[string]struct{}, len(page1Items)*2)
	var newItems []CatalogItem
	totalFetched := len(page1Items)

	if bootstrapping {
		return nil, totalFetched
	}

	tailUnseen := 0
	tailStart := len(page1Items) - defaultTailWindow
	if tailStart < 0 {
		tailStart = 0
	}

	for idx, it := range page1Items {
		if _, dup := seenInRun[it.ExternalID]; dup {
			continue
		}
		seenInRun[it.ExternalID] = struct{}{}
		if !p.ring.Contains(it.ExternalID) {
			newItems = append(newItems, it)
			if idx >= tailStart {
				tailUnseen++
			}
		}
	}

	// Only traverse pages 2..3 if page 1 appears full (>= 50 items) and its tail still contains unseen items.
	if len(page1Items) >= 50 && tailUnseen > 0 {
		consecKnown := 0
		for page := 2; page <= defaultMaxPages; page++ {
			res, err := p.source.FetchPage(ctx, page)
			if err != nil {
				p.logger.Warn("failed to fetch overflow page during burst", slog.Int("page", page), slog.Any("err", err))
				break
			}
			totalFetched += len(res.Items)
			if len(res.Items) == 0 {
				break
			}
			stopEarly := false
			for _, it := range res.Items {
				if _, dup := seenInRun[it.ExternalID]; dup {
					if p.ring.Contains(it.ExternalID) {
						consecKnown++
						if consecKnown >= defaultConsecutiveKnown {
							stopEarly = true
							break
						}
					}
					continue
				}
				seenInRun[it.ExternalID] = struct{}{}
				if p.ring.Contains(it.ExternalID) {
					consecKnown++
					if consecKnown >= defaultConsecutiveKnown {
						stopEarly = true
						break
					}
					continue
				}
				consecKnown = 0
				newItems = append(newItems, it)
			}
			if stopEarly {
				break
			}
		}
	}

	return newItems, totalFetched
}

func (p *Poller) commitKnownItems(ctx context.Context, items []CatalogItem, totalCount *int64, now time.Time) error {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ExternalID)
	}
	if p.store != nil {
		if len(ids) > 0 {
			if err := p.store.MarkKnownItems(ctx, p.source.ID(), ids, now); err != nil {
				return fmt.Errorf("mark known items: %w", err)
			}
		}
		if err := p.store.UpdateSourceState(ctx, store.SourceState{
			SourceID:             p.source.ID(),
			LastCheckAt:          &now,
			TotalCount:           totalCount,
			ConsecutiveZeroCount: 0,
			UpdatedAt:            now,
		}); err != nil {
			return fmt.Errorf("update source state: %w", err)
		}
	}
	// Insert into ring oldest-to-newest (reversed from newest-first feed) after DB write.
	for i := len(ids) - 1; i >= 0; i-- {
		p.ring.Add(ids[i])
	}
	return nil
}

func (p *Poller) computeInterval(newCount, zeroItemStreak int, hadErr bool) time.Duration {
	if zeroItemStreak >= defaultSilentZeroThreshold {
		if zeroItemStreak >= 5 {
			return 60*time.Minute + p.jitterFn()
		}
		return 30*time.Minute + p.jitterFn()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if hadErr {
		return 10*time.Minute + p.jitterFn()
	}

	var base time.Duration
	switch {
	case newCount > 35:
		p.zeroNewStreak = 0
		base = 5 * time.Minute
	case newCount > 0:
		p.zeroNewStreak = 0
		base = 10 * time.Minute
	default:
		p.zeroNewStreak++
		switch {
		case p.zeroNewStreak == 1:
			base = 10 * time.Minute
		case p.zeroNewStreak == 2:
			base = 15 * time.Minute
		default:
			base = 20 * time.Minute
		}
	}
	return base + p.jitterFn()
}
