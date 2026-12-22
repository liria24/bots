package vrcitems

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/sync/singleflight"
)

const (
	ModeActive   = "active"
	ModeDryRun   = "dry-run"
	ModeDisabled = "disabled"

	defaultRingCapacity        = 10000
	defaultMaxPages            = 3
	defaultTailWindow          = 10
	defaultConsecutiveKnown    = 10
	defaultSilentZeroThreshold = 3
	defaultManualCacheTTL      = 3 * time.Minute
	defaultFetchTimeout        = 45 * time.Second
	defaultBroadcastTimeout    = 2 * time.Minute
	defaultCommitTimeout       = 15 * time.Second
	maxEnrichItemsPerCycle     = 20
	enrichConcurrency          = 3
	enrichPerItemTimeout       = 5 * time.Second
	enrichTotalTimeout         = 15 * time.Second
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
	source           ItemSource
	store            *store.Store
	safety           *SafetyFilter
	mode             string
	ring             *KnownRing
	logger           *slog.Logger
	nowFn            func() time.Time
	jitterFn         func() time.Duration
	broadcastTimeout time.Duration

	broadcastFn BroadcasterFunc
	alertFn     AlertFunc
	presenceFn  PresenceUpdateFunc

	sf         singleflight.Group
	stopMu     sync.Mutex
	stopped    bool
	stopCtx    context.Context
	stopCancel context.CancelFunc
	inFlightWG sync.WaitGroup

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

// WithBroadcastTimeout overrides the independent timeout used for Broadcast + DB commit.
func WithBroadcastTimeout(d time.Duration) PollerOption {
	return func(p *Poller) {
		if d > 0 {
			p.broadcastTimeout = d
		}
	}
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
	stopCtx, stopCancel := context.WithCancel(context.Background())
	p := &Poller{
		source:           source,
		store:            st,
		safety:           safety,
		mode:             ModeActive,
		ring:             NewKnownRing(defaultRingCapacity),
		logger:           logger.With(slog.String("source", source.ID())),
		nowFn:            time.Now,
		broadcastTimeout: defaultBroadcastTimeout,
		stopCtx:          stopCtx,
		stopCancel:       stopCancel,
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

// Run executes the adaptive polling loop until ctx is cancelled or Shutdown is called.
func (p *Poller) Run(ctx context.Context) {
	if p.mode == ModeDisabled {
		p.logger.Info("vrc-items poller disabled via VRCITEMS_MODE=disabled")
		select {
		case <-ctx.Done():
		case <-p.stopCtx.Done():
		}
		return
	}

	for {
		if ctx.Err() != nil || p.stopCtx.Err() != nil {
			return
		}
		summary, nextWait, err := p.PollOnce(ctx)
		if err != nil {
			if p.stopCtx.Err() != nil || ctx.Err() != nil {
				return
			}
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
		case <-p.stopCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Shutdown signals the poller to stop starting new fetches and waits for any active
// broadcast/commit cycle to complete within ctx.
func (p *Poller) Shutdown(ctx context.Context) {
	p.stopMu.Lock()
	p.stopped = true
	p.stopCancel()
	p.stopMu.Unlock()

	done := make(chan struct{})
	go func() {
		p.inFlightWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

type pollFlightResult struct {
	summary  CheckSummary
	nextWait time.Duration
}

// CheckNow executes a manual check protected by shared singleflight and a 3-minute result cache.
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

	summary, _, err := p.PollOnce(ctx)
	return summary, err
}

// PollOnce runs one serialized poll cycle (shared across Run and CheckNow via singleflight)
// and returns the summary and computed adaptive next delay (including jitter).
func (p *Poller) PollOnce(ctx context.Context) (CheckSummary, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return CheckSummary{SourceID: p.source.ID(), CheckedAt: p.nowFn().UTC()}, p.computeInterval(0, 0, true), err
	}
	if err := p.stopCtx.Err(); err != nil {
		return CheckSummary{SourceID: p.source.ID(), CheckedAt: p.nowFn().UTC()}, p.computeInterval(0, 0, true), err
	}

	ch := p.sf.DoChan("poll:"+p.source.ID(), func() (any, error) {
		p.stopMu.Lock()
		if p.stopped {
			p.stopMu.Unlock()
			return pollFlightResult{
				summary:  CheckSummary{SourceID: p.source.ID(), CheckedAt: p.nowFn().UTC()},
				nextWait: p.computeInterval(0, 0, true),
			}, p.stopCtx.Err()
		}
		p.inFlightWG.Add(1)
		p.stopMu.Unlock()
		defer p.inFlightWG.Done()

		workCtx := context.WithoutCancel(ctx)
		summary, nextWait, err := p.pollOnceLocked(workCtx)
		return pollFlightResult{summary: summary, nextWait: nextWait}, err
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			if pr, ok := res.Val.(pollFlightResult); ok {
				return pr.summary, pr.nextWait, res.Err
			}
			return CheckSummary{SourceID: p.source.ID(), CheckedAt: p.nowFn().UTC()}, p.computeInterval(0, 0, true), res.Err
		}
		pr := res.Val.(pollFlightResult)
		return pr.summary, pr.nextWait, nil
	case <-ctx.Done():
		return CheckSummary{SourceID: p.source.ID(), CheckedAt: p.nowFn().UTC()}, p.computeInterval(0, 0, true), ctx.Err()
	}
}

func (p *Poller) pollOnceLocked(ctx context.Context) (CheckSummary, time.Duration, error) {
	now := p.nowFn().UTC()
	summary := CheckSummary{
		SourceID:  p.source.ID(),
		DryRun:    p.mode == ModeDryRun,
		CheckedAt: now,
	}

	fetchCtx, fetchCancel := context.WithTimeout(ctx, defaultFetchTimeout)
	stopCancel := context.AfterFunc(p.stopCtx, fetchCancel)
	page1, err := p.source.FetchPage(fetchCtx, 1)
	if err != nil {
		stopCancel()
		fetchCancel()
		return summary, p.computeInterval(0, 0, true), err
	}

	summary.TotalCount = page1.TotalCount

	// Silent selector breakage / challenge detection on HTTP 200 with 0 items.
	if len(page1.Items) == 0 {
		stopCancel()
		fetchCancel()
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
			cCtx, cCancel := context.WithTimeout(ctx, defaultCommitTimeout)
			_ = p.store.UpdateSourceState(cCtx, store.SourceState{
				SourceID:             p.source.ID(),
				LastCheckAt:          &now,
				TotalCount:           page1.TotalCount,
				ConsecutiveZeroCount: streak,
				UpdatedAt:            now,
			})
			cCancel()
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
	allNew, totalFetched := p.collectNewItems(fetchCtx, page1.Items, bootstrapping)
	stopCancel()
	fetchCancel()
	summary.FetchedCount = totalFetched

	// First-run bootstrap seeds known IDs (oldest-to-newest) without blasting subscribers with 60 old items.
	if bootstrapping {
		summary.Bootstrapped = true
		if p.mode == ModeActive {
			chronological := slices.Clone(page1.Items)
			slices.Reverse(chronological)
			cCtx, cCancel := context.WithTimeout(ctx, defaultCommitTimeout)
			err := p.commitKnownItems(cCtx, chronological, page1.TotalCount, now)
			cCancel()
			if err != nil {
				return summary, p.computeInterval(0, 0, false), err
			}
		}
		if p.presenceFn != nil && page1.TotalCount != nil && p.mode == ModeActive {
			pCtx, pCancel := context.WithTimeout(ctx, 5*time.Second)
			p.presenceFn(pCtx, *page1.TotalCount)
			pCancel()
		}
		p.recordCachedSummary(summary)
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
		p.recordCachedSummary(summary)
		return summary, p.computeInterval(len(allNew), 0, false), nil
	}

	// Enrich newly discovered active items with detail metadata (multi-images, category,
	// description, variations, tags) before broadcasting, falling back gracefully per item.
	if len(filtered) > 0 {
		if enricher, ok := p.source.(ItemDetailEnricher); ok {
			p.enrichItems(enricher, filtered)
			// Re-apply blocklist in case EnrichItem populated a previously missing ShopID.
			if p.safety != nil {
				filtered, err = p.safety.FilterItems(ctx, filtered)
				if err != nil {
					return summary, p.computeInterval(0, 0, false), fmt.Errorf("re-apply safety blocklist after enrichment: %w", err)
				}
				summary.NewCount = len(filtered)
			}
		}
	}

	// Broadcast in batches with per-batch timeout while honoring stopCtx between batches.
	// Always commit any already-delivered prefix on mid-batch errors to prevent infinite duplicates.
	itemsToCommit := allNew
	if len(filtered) > 0 && p.broadcastFn != nil {
		if err := p.stopCtx.Err(); err != nil {
			return summary, p.computeInterval(len(allNew), 0, true), err
		}
		var lastSentExternalID string
		sentCount := 0
		stoppedMidBatch := false
		for i := 0; i < len(filtered); i += maxEmbedsPerMessage {
			if err := p.stopCtx.Err(); err != nil {
				stoppedMidBatch = true
				break
			}
			end := min(i+maxEmbedsPerMessage, len(filtered))
			batch := filtered[i:end]
			bCtx, bCancel := context.WithTimeout(p.stopCtx, p.broadcastTimeout)
			bErr := p.broadcastFn(bCtx, p.source, batch)
			bCancel()
			if bErr != nil {
				if p.stopCtx.Err() != nil {
					stoppedMidBatch = true
					break
				}
				if sentCount > 0 {
					prefix := prefixUpToID(allNew, lastSentExternalID)
					cCtx, cCancel := context.WithTimeout(context.Background(), defaultCommitTimeout)
					_ = p.commitKnownItems(cCtx, prefix, page1.TotalCount, now)
					cCancel()
				}
				p.logger.Error("broadcast failed; unsent items remain unmarked so next poll can retry",
					slog.Int("sent_prefix_count", sentCount),
					slog.Any("err", bErr),
				)
				return summary, p.computeInterval(len(allNew), 0, true), bErr
			}
			sentCount = end
			lastSentExternalID = batch[len(batch)-1].ExternalID
		}
		if stoppedMidBatch {
			if sentCount == 0 {
				return summary, p.computeInterval(len(allNew), 0, true), p.stopCtx.Err()
			}
			itemsToCommit = prefixUpToID(allNew, lastSentExternalID)
			commitTimeout := min(defaultCommitTimeout, 5*time.Second)
			cCtx, cCancel := context.WithTimeout(context.Background(), commitTimeout)
			_ = p.commitKnownItems(cCtx, itemsToCommit, page1.TotalCount, now)
			cCancel()
			return summary, p.computeInterval(len(itemsToCommit), 0, true), p.stopCtx.Err()
		}
	}

	// Mark ALL unseen items (including blocked items) as known oldest-to-newest so blocked items are not re-evaluated.
	cCtx, cCancel := context.WithTimeout(context.Background(), defaultCommitTimeout)
	err = p.commitKnownItems(cCtx, itemsToCommit, page1.TotalCount, now)
	cCancel()
	if err != nil {
		return summary, p.computeInterval(len(allNew), 0, false), err
	}
	if p.presenceFn != nil && page1.TotalCount != nil && p.stopCtx.Err() == nil {
		pCtx, pCancel := context.WithTimeout(context.Background(), 5*time.Second)
		p.presenceFn(pCtx, *page1.TotalCount)
		pCancel()
	}

	p.recordCachedSummary(summary)
	return summary, p.computeInterval(len(allNew), 0, false), nil
}

func (p *Poller) enrichItems(enricher ItemDetailEnricher, items []CatalogItem) {
	limit := min(len(items), maxEnrichItemsPerCycle)
	if limit <= 0 {
		return
	}
	totalCtx, totalCancel := context.WithTimeout(p.stopCtx, enrichTotalTimeout)
	defer totalCancel()

	workers := min(enrichConcurrency, limit)
	jobs := make(chan int, limit)
	for i := 0; i < limit; i++ {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if totalCtx.Err() != nil {
					return
				}
				itemCtx, itemCancel := context.WithTimeout(totalCtx, enrichPerItemTimeout)
				enriched, err := enricher.EnrichItem(itemCtx, items[idx])
				itemCancel()
				if err != nil {
					p.logger.Debug("item detail enrichment failed; using listing data",
						slog.String("external_id", items[idx].ExternalID),
						slog.Any("err", err),
					)
					continue
				}
				items[idx] = enriched
			}
		}()
	}
	wg.Wait()
}

func prefixUpToID(items []CatalogItem, targetID string) []CatalogItem {
	for i, it := range items {
		if it.ExternalID == targetID {
			return items[:i+1]
		}
	}
	return nil
}

func (p *Poller) recordCachedSummary(summary CheckSummary) {
	p.mu.Lock()
	cp := summary
	p.lastManualSummary = &cp
	p.mu.Unlock()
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

	// Reverse from newest-first feed to chronological oldest-to-newest for Discord display & DB rowid order.
	slices.Reverse(newItems)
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
	// items/ids are already ordered oldest-to-newest; insert sequentially into the ring.
	for _, id := range ids {
		p.ring.Add(id)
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
