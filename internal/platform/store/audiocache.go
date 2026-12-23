package store

import (
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	// AudioCacheSegmentWindow holds newly inserted entries (20% budget, LRU).
	AudioCacheSegmentWindow = "window"
	// AudioCacheSegmentMain holds admitted frequently accessed entries (80% budget, time-decaying LFU).
	AudioCacheSegmentMain = "main"
	// AudioCacheDecayHalfLife halves an entry's frequency score every 24 hours without hits.
	AudioCacheDecayHalfLife = 24 * time.Hour
	// MaxTTSCacheEntries caps the number of rows in tts_audio_cache so the in-memory existence filter
	// stays strictly bounded (~2.2 MiB) even when many tiny audio chunks are cached.
	MaxTTSCacheEntries = 65536

	audioCacheTouchThrottle   = 5 * time.Minute
	evictScanBatchSize        = 64
	evictDeleteBatchSize      = 500
	evictHysteresisMinBytes   = 1 << 20 // enable 2% low-water target at >= 1 MiB
	evictHysteresisMinEntries = 256     // enable 2% low-water target at >= 256 entries
)

// AudioCacheEntry represents a cached TTS Opus utterance in tts_cache.db.
// OpusBlob stores 4-byte little-endian length-prefixed Opus frames compatible with voice.NewOpusReader.
type AudioCacheEntry struct {
	CacheKey       string
	Provider       string
	VoiceID        string
	StyleID        int
	SpeedScale     float64
	TextHash       string
	OpusBlob       []byte
	ByteSize       int64
	Segment        string
	HitScore       float64
	ScoreUpdatedAt time.Time
	LastAccessedAt time.Time
	CreatedAt      time.Time
}

func cacheKeyPrefix(cacheKey string) [16]byte {
	var prefix [16]byte
	if len(cacheKey) >= 32 {
		if n, err := hex.Decode(prefix[:], []byte(cacheKey[:32])); err == nil && n == 16 {
			return prefix
		}
	}
	sum := sha256.Sum256([]byte(cacheKey))
	copy(prefix[:], sum[:16])
	return prefix
}

func (s *Store) loadKnownCacheKeys(ctx context.Context) error {
	rows, err := s.ttsCache.reader.QueryContext(ctx, `SELECT cache_key FROM tts_audio_cache;`)
	if err != nil {
		return err
	}
	allKeys, err := collectRows(rows, func(r *sql.Rows) (string, error) {
		var k string
		err := r.Scan(&k)
		return k, err
	})
	if err != nil {
		return err
	}

	keys := make(map[[16]byte]uint16, len(allKeys))
	for _, k := range allKeys {
		p := cacheKeyPrefix(k)
		if keys[p] < math.MaxUint16 {
			keys[p]++
		}
	}

	s.cacheKeysMu.Lock()
	s.knownCacheKeys = keys
	s.knownCacheEntries = len(allKeys)
	s.cacheKeysMu.Unlock()
	return nil
}

func (s *Store) hasKnownCacheKey(cacheKey string) bool {
	p := cacheKeyPrefix(cacheKey)
	s.cacheKeysMu.RLock()
	ok := s.knownCacheKeys[p] > 0
	s.cacheKeysMu.RUnlock()
	return ok
}

func (s *Store) addKnownCacheKeyLocked(cacheKey string) {
	if s.knownCacheKeys == nil {
		s.knownCacheKeys = make(map[[16]byte]uint16)
	}
	p := cacheKeyPrefix(cacheKey)
	if s.knownCacheKeys[p] < math.MaxUint16 {
		s.knownCacheKeys[p]++
	}
	s.knownCacheEntries++
}

func (s *Store) removeKnownCacheKeyLocked(cacheKey string) {
	if s.knownCacheKeys == nil {
		return
	}
	p := cacheKeyPrefix(cacheKey)
	if cur := s.knownCacheKeys[p]; cur <= 1 {
		delete(s.knownCacheKeys, p)
	} else {
		s.knownCacheKeys[p] = cur - 1
	}
	if s.knownCacheEntries > 0 {
		s.knownCacheEntries--
	}
}

func decayedLFUScore(score float64, updatedAtUnix, nowUnix int64) float64 {
	if score <= 0 {
		return 0
	}
	if updatedAtUnix <= 0 || nowUnix <= updatedAtUnix {
		return score
	}
	dt := float64(nowUnix - updatedAtUnix)
	halfLife := AudioCacheDecayHalfLife.Seconds()
	if halfLife <= 0 {
		return score
	}
	return score * math.Pow(0.5, dt/halfLife)
}

type cacheCandidate struct {
	key            string
	byteSize       int64
	segment        string
	hitScore       float64
	scoreUpdatedAt int64
	lastAccessedAt int64
	createdAt      int64
	decayedScore   float64
}

type mainCandidateHeap []cacheCandidate

func (h mainCandidateHeap) Len() int { return len(h) }
func (h mainCandidateHeap) Less(i, j int) bool {
	if math.Abs(h[i].decayedScore-h[j].decayedScore) > 1e-9 {
		return h[i].decayedScore < h[j].decayedScore
	}
	if h[i].lastAccessedAt != h[j].lastAccessedAt {
		return h[i].lastAccessedAt < h[j].lastAccessedAt
	}
	if h[i].createdAt != h[j].createdAt {
		return h[i].createdAt < h[j].createdAt
	}
	return h[i].key < h[j].key
}
func (h mainCandidateHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *mainCandidateHeap) Push(x any)   { *h = append(*h, x.(cacheCandidate)) }
func (h *mainCandidateHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func scanCacheCandidate(rows *sql.Rows) (cacheCandidate, error) {
	var c cacheCandidate
	if err := rows.Scan(&c.key, &c.byteSize, &c.segment, &c.hitScore, &c.scoreUpdatedAt, &c.lastAccessedAt, &c.createdAt); err != nil {
		return cacheCandidate{}, err
	}
	if c.scoreUpdatedAt == 0 {
		c.scoreUpdatedAt = c.lastAccessedAt
	}
	return c, nil
}

// GetAudioCache looks up a cached Opus blob by cacheKey and records a throttled hit/LRU update.
// Segment promotion (Window -> Main) is performed strictly during Window eviction via TinyLFU admission,
// never unconditionally on hit. Misses short-circuit via the bounded in-memory prefix set without
// issuing any SQLite query.
func (s *Store) GetAudioCache(ctx context.Context, cacheKey string, now time.Time) (*AudioCacheEntry, error) {
	if !s.hasKnownCacheKey(cacheKey) {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var entry AudioCacheEntry
	var scoreUpdatedAt, lastAccessed, createdAt int64
	err := s.ttsCache.reader.QueryRowContext(ctx,
		`SELECT cache_key, provider, voice_id, style_id, speed_scale, text_hash, opus_blob, byte_size,
		        segment, hit_score, score_updated_at, last_accessed_at, created_at
		 FROM tts_audio_cache
		 WHERE cache_key = ?;`,
		cacheKey,
	).Scan(
		&entry.CacheKey, &entry.Provider, &entry.VoiceID, &entry.StyleID, &entry.SpeedScale, &entry.TextHash,
		&entry.OpusBlob, &entry.ByteSize, &entry.Segment, &entry.HitScore, &scoreUpdatedAt,
		&lastAccessed, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get audio cache: %w", err)
	}
	if entry.Segment != AudioCacheSegmentMain {
		entry.Segment = AudioCacheSegmentWindow
	}
	entry.LastAccessedAt = time.Unix(lastAccessed, 0).UTC()
	entry.CreatedAt = time.Unix(createdAt, 0).UTC()
	if scoreUpdatedAt == 0 {
		scoreUpdatedAt = lastAccessed
	}
	entry.ScoreUpdatedAt = time.Unix(scoreUpdatedAt, 0).UTC()

	// Buffer hit in memory and trigger a non-blocking async flush at most once per 5-minute throttle window.
	keyPrefix := cacheKeyPrefix(cacheKey)
	s.touchMu.Lock()
	pt := s.pendingTouch[cacheKey]
	pt.hits++
	if now.After(pt.lastAccessed) {
		pt.lastAccessed = now
	}
	s.pendingTouch[cacheKey] = pt
	lastSync := s.lastTouchSync[keyPrefix]
	shouldFlush := (!lastSync.IsZero() && now.Sub(lastSync) >= audioCacheTouchThrottle) ||
		(lastSync.IsZero() && now.Sub(entry.LastAccessedAt) >= audioCacheTouchThrottle)
	s.touchMu.Unlock()

	if shouldFlush && s.touchFlushCh != nil {
		select {
		case s.touchFlushCh <- struct{}{}:
		default:
		}
	}

	entry.LastAccessedAt = now
	return &entry, nil
}

func (s *Store) takePendingTouches() map[string]pendingCacheTouch {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	if len(s.pendingTouch) == 0 {
		return nil
	}
	out := s.pendingTouch
	s.pendingTouch = make(map[string]pendingCacheTouch)
	return out
}

func (s *Store) restorePendingTouches(touches map[string]pendingCacheTouch) {
	if len(touches) == 0 {
		return
	}
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	for k, v := range touches {
		cur := s.pendingTouch[k]
		cur.hits += v.hits
		if v.lastAccessed.After(cur.lastAccessed) {
			cur.lastAccessed = v.lastAccessed
		}
		s.pendingTouch[k] = cur
	}
}

func (s *Store) flushPendingCacheTouches(ctx context.Context) error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	touches := s.takePendingTouches()
	if len(touches) == 0 {
		return nil
	}
	if err := withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		return s.flushCacheTouchesTx(ctx, tx, touches)
	}); err != nil {
		s.restorePendingTouches(touches)
		return err
	}
	s.touchMu.Lock()
	var pruneRef time.Time
	for k, pt := range touches {
		s.lastTouchSync[cacheKeyPrefix(k)] = pt.lastAccessed
		if pt.lastAccessed.After(pruneRef) {
			pruneRef = pt.lastAccessed
		}
	}
	s.pruneTouchSyncLocked(pruneRef)
	s.touchMu.Unlock()
	return nil
}

func (s *Store) pruneTouchSyncLocked(ref time.Time) {
	if ref.IsZero() || len(s.lastTouchSync) == 0 {
		return
	}
	cutoff := ref.Add(-2 * audioCacheTouchThrottle)
	for p, ts := range s.lastTouchSync {
		if ts.Before(cutoff) {
			delete(s.lastTouchSync, p)
		}
	}
}

func (s *Store) flushCacheTouchesTx(ctx context.Context, tx *sql.Tx, touches map[string]pendingCacheTouch) error {
	if len(touches) == 0 {
		return nil
	}
	halfLife := AudioCacheDecayHalfLife.Seconds()
	updStmt, err := tx.PrepareContext(ctx,
		`UPDATE tts_audio_cache
		 SET
		   hit_score = CASE
		     WHEN COALESCE(NULLIF(score_updated_at, 0), last_accessed_at) >= MAX(last_accessed_at, ?)
		       THEN hit_score + ?
		     ELSE hit_score * POWER(0.5, CAST((MAX(last_accessed_at, ?) - COALESCE(NULLIF(score_updated_at, 0), last_accessed_at)) AS REAL) / ?) + ?
		   END,
		   score_updated_at = MAX(last_accessed_at, ?),
		   last_accessed_at = MAX(last_accessed_at, ?)
		 WHERE cache_key = ?;`,
	)
	if err != nil {
		return err
	}
	defer updStmt.Close()

	for k, pt := range touches {
		if pt.hits <= 0 {
			continue
		}
		touchUnix := pt.lastAccessed.Unix()
		hits := float64(pt.hits)
		if _, err := updStmt.ExecContext(ctx, touchUnix, hits, touchUnix, halfLife, hits, touchUnix, touchUnix, k); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) queryWindowBatch(
	ctx context.Context,
	tx *sql.Tx,
	excludeKey string,
	hasCursor bool,
	cursorLast, cursorCreated int64,
	cursorKey string,
) ([]cacheCandidate, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if !hasCursor {
		rows, err = tx.QueryContext(ctx,
			`SELECT cache_key, byte_size, segment, hit_score, score_updated_at, last_accessed_at, created_at
			 FROM tts_audio_cache
			 WHERE segment = ? AND cache_key != ?
			 ORDER BY last_accessed_at ASC, created_at ASC, cache_key ASC
			 LIMIT ?;`,
			AudioCacheSegmentWindow, excludeKey, evictScanBatchSize,
		)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT cache_key, byte_size, segment, hit_score, score_updated_at, last_accessed_at, created_at
			 FROM tts_audio_cache
			 WHERE segment = ? AND cache_key != ?
			   AND (last_accessed_at > ?
			        OR (last_accessed_at = ? AND created_at > ?)
			        OR (last_accessed_at = ? AND created_at = ? AND cache_key > ?))
			 ORDER BY last_accessed_at ASC, created_at ASC, cache_key ASC
			 LIMIT ?;`,
			AudioCacheSegmentWindow, excludeKey,
			cursorLast, cursorLast, cursorCreated, cursorLast, cursorCreated, cursorKey,
			evictScanBatchSize,
		)
	}
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanCacheCandidate)
}

func (s *Store) queryMainBatch(
	ctx context.Context,
	tx *sql.Tx,
	excludeKey string,
	hasCursor bool,
	cursorScore float64,
	cursorLast int64,
	cursorKey string,
) ([]cacheCandidate, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if !hasCursor {
		rows, err = tx.QueryContext(ctx,
			`SELECT cache_key, byte_size, segment, hit_score, score_updated_at, last_accessed_at, created_at
			 FROM tts_audio_cache
			 WHERE segment = ? AND cache_key != ?
			 ORDER BY hit_score ASC, last_accessed_at ASC, cache_key ASC
			 LIMIT ?;`,
			AudioCacheSegmentMain, excludeKey, evictScanBatchSize,
		)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT cache_key, byte_size, segment, hit_score, score_updated_at, last_accessed_at, created_at
			 FROM tts_audio_cache
			 WHERE segment = ? AND cache_key != ?
			   AND (hit_score > ?
			        OR (hit_score = ? AND last_accessed_at > ?)
			        OR (hit_score = ? AND last_accessed_at = ? AND cache_key > ?))
			 ORDER BY hit_score ASC, last_accessed_at ASC, cache_key ASC
			 LIMIT ?;`,
			AudioCacheSegmentMain, excludeKey,
			cursorScore, cursorScore, cursorLast, cursorScore, cursorLast, cursorKey,
			evictScanBatchSize,
		)
	}
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanCacheCandidate)
}

type cacheEvictionState struct {
	excludeKey        string
	maxBytes          int64
	maxEntries        int
	targetBytes       int64
	targetEntries     int
	windowBudget      int64
	mainBudget        int64
	windowEntryBudget int
	mainEntryBudget   int
	evalNowUnix       int64

	total         int64
	windowBytes   int64
	mainBytes     int64
	totalEntries  int
	windowEntries int
	mainEntries   int

	mainHeap      mainCandidateHeap
	mainHasCursor bool
	mainCurScore  float64
	mainCurLast   int64
	mainCurKey    string
	mainExhausted bool

	winHasCursor bool
	winCurLast   int64
	winCurCreate int64
	winCurKey    string
	winExhausted bool

	promotedSizes map[string]int64
	deferredWin   []cacheCandidate
	evictedKeys   []string
}

func newCacheEvictionState(
	excludeKey string,
	maxBytes int64,
	maxEntries int,
	total, windowBytes int64,
	totalEntries, windowEntries int,
	evalNowUnix int64,
) *cacheEvictionState {
	targetBytes := maxBytes
	if maxBytes >= evictHysteresisMinBytes {
		targetBytes = max(int64(1), (maxBytes*98)/100)
	}
	targetEntries := maxEntries
	if maxEntries >= evictHysteresisMinEntries {
		targetEntries = max(1, (maxEntries*98)/100)
	}
	windowBudget := max(int64(1), targetBytes/5)
	windowEntryBudget := max(1, targetEntries/5)
	st := &cacheEvictionState{
		excludeKey:        excludeKey,
		maxBytes:          maxBytes,
		maxEntries:        maxEntries,
		targetBytes:       targetBytes,
		targetEntries:     targetEntries,
		windowBudget:      windowBudget,
		mainBudget:        targetBytes - windowBudget,
		windowEntryBudget: windowEntryBudget,
		mainEntryBudget:   targetEntries - windowEntryBudget,
		evalNowUnix:       evalNowUnix,
		total:             total,
		windowBytes:       windowBytes,
		mainBytes:         max(int64(0), total-windowBytes),
		totalEntries:      totalEntries,
		windowEntries:     windowEntries,
		mainEntries:       max(0, totalEntries-windowEntries),
		promotedSizes:     make(map[string]int64),
	}
	heap.Init(&st.mainHeap)
	return st
}

func (st *cacheEvictionState) overCap() bool {
	return (st.targetBytes > 0 && st.total > st.targetBytes) || (st.targetEntries > 0 && st.totalEntries > st.targetEntries)
}

func (st *cacheEvictionState) overWindowCap() bool {
	return (st.targetBytes > 0 && st.windowBytes > st.windowBudget) || (st.targetEntries > 0 && st.windowEntries > st.windowEntryBudget)
}

func (st *cacheEvictionState) canFitMain(sz int64) bool {
	byteOK := st.targetBytes <= 0 || st.mainBytes+sz <= st.mainBudget
	entryOK := st.targetEntries <= 0 || st.mainEntries+1 <= st.mainEntryBudget
	return byteOK && entryOK
}

func (st *cacheEvictionState) markDeletedMain(v cacheCandidate) {
	if sz, wasPromoted := st.promotedSizes[v.key]; wasPromoted {
		delete(st.promotedSizes, v.key)
		st.evictedKeys = append(st.evictedKeys, v.key)
		st.mainBytes -= sz
		st.total -= sz
		st.mainEntries--
		st.totalEntries--
		return
	}
	st.evictedKeys = append(st.evictedKeys, v.key)
	st.mainBytes -= v.byteSize
	st.total -= v.byteSize
	st.mainEntries--
	st.totalEntries--
}

func (st *cacheEvictionState) markDeletedWindow(wc cacheCandidate) {
	st.evictedKeys = append(st.evictedKeys, wc.key)
	st.windowBytes -= wc.byteSize
	st.total -= wc.byteSize
	st.windowEntries--
	st.totalEntries--
}

func (st *cacheEvictionState) promoteWindow(wc cacheCandidate) {
	st.promotedSizes[wc.key] = wc.byteSize
	wc.segment = AudioCacheSegmentMain
	st.windowBytes -= wc.byteSize
	st.mainBytes += wc.byteSize
	st.windowEntries--
	st.mainEntries++
	heap.Push(&st.mainHeap, wc)
}

func (s *Store) ensureColdMainCandidate(ctx context.Context, tx *sql.Tx, st *cacheEvictionState) error {
	for !st.mainExhausted {
		if st.mainHasCursor && st.mainHeap.Len() > 0 {
			if _, promoted := st.promotedSizes[st.mainHeap[0].key]; !promoted {
				return nil
			}
		}
		batch, err := s.queryMainBatch(ctx, tx, st.excludeKey, st.mainHasCursor, st.mainCurScore, st.mainCurLast, st.mainCurKey)
		if err != nil {
			return fmt.Errorf("query main cache batch: %w", err)
		}
		if len(batch) < evictScanBatchSize {
			st.mainExhausted = true
		}
		for _, mc := range batch {
			st.mainHasCursor = true
			st.mainCurScore = mc.hitScore
			st.mainCurLast = mc.lastAccessedAt
			st.mainCurKey = mc.key
			mc.decayedScore = decayedLFUScore(mc.hitScore, mc.scoreUpdatedAt, st.evalNowUnix)
			heap.Push(&st.mainHeap, mc)
		}
	}
	return nil
}

// PutAudioCache stores an Opus blob, maintains total_bytes and window_bytes in O(1) via tts_cache_meta,
// and evicts lazily using indexed LIMIT batches + a min-heap (Window-LRU 20% + TinyLFU admission + Main LFU 80%),
// enforcing both maxBytes and MaxTTSCacheEntries.
func (s *Store) PutAudioCache(ctx context.Context, entry AudioCacheEntry, maxBytes int64) error {
	maxEntries := s.maxTTSCacheEntries
	if maxEntries <= 0 {
		maxEntries = MaxTTSCacheEntries
	}
	return s.putAudioCache(ctx, entry, maxBytes, maxEntries)
}

func (s *Store) putAudioCache(ctx context.Context, entry AudioCacheEntry, maxBytes int64, maxEntries int) error {
	now := entry.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	lastAccessed := entry.LastAccessedAt
	if lastAccessed.IsZero() {
		lastAccessed = now
	}
	if entry.ByteSize <= 0 {
		entry.ByteSize = int64(len(entry.OpusBlob))
	}
	entry.Provider = cmp.Or(entry.Provider, "voicevox")
	segment := entry.Segment
	if segment != AudioCacheSegmentMain {
		segment = AudioCacheSegmentWindow
	}
	scoreUpdatedUnix := lastAccessed.Unix()
	if !entry.ScoreUpdatedAt.IsZero() {
		scoreUpdatedUnix = entry.ScoreUpdatedAt.Unix()
	}
	lastUnix := lastAccessed.Unix()

	var touches map[string]pendingCacheTouch
	var evictedKeys []string
	var insertedNew bool

	// Lock order invariant: flushMu -> withImmediateTx -> leaf locks (cacheKeysMu, touchMu) post-commit.
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	err := withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		var total, windowBytes int64
		var totalEntries, windowEntries int
		var err error
		_, insertedNew, total, windowBytes, totalEntries, windowEntries, err = s.upsertAudioCacheRowTx(ctx, tx, entry, segment, scoreUpdatedUnix, lastUnix, now.Unix())
		if err != nil {
			return err
		}

		needByteEvict := maxBytes > 0 && total > maxBytes
		needEntryEvict := maxEntries > 0 && totalEntries > maxEntries
		if !needByteEvict && !needEntryEvict {
			return nil
		}

		// Flush buffered hits so LFU scores and recency timestamps are exact prior to eviction.
		touches = s.takePendingTouches()
		delete(touches, entry.CacheKey)
		if err := s.flushCacheTouchesTx(ctx, tx, touches); err != nil {
			return fmt.Errorf("flush pending cache touches: %w", err)
		}

		evalNowUnix := lastUnix
		for _, pt := range touches {
			if u := pt.lastAccessed.Unix(); u > evalNowUnix {
				evalNowUnix = u
			}
		}

		st := newCacheEvictionState(entry.CacheKey, maxBytes, maxEntries, total, windowBytes, totalEntries, windowEntries, evalNowUnix)
		if err := s.trimWindowAndAdmitTx(ctx, tx, st); err != nil {
			return err
		}
		if err := s.evictMainToCapTx(ctx, tx, st); err != nil {
			return err
		}
		if err := s.evictWindowFallbackTx(ctx, tx, st); err != nil {
			return err
		}
		if err := s.applyEvictionBatchesTx(ctx, tx, st); err != nil {
			return err
		}
		evictedKeys = st.evictedKeys
		return nil
	})
	if err != nil {
		s.restorePendingTouches(touches)
		return err
	}

	s.updateInMemoryCacheState(entry.CacheKey, insertedNew, lastAccessed, touches, evictedKeys)
	return nil
}

func (s *Store) upsertAudioCacheRowTx(
	ctx context.Context,
	tx *sql.Tx,
	entry AudioCacheEntry,
	segment string,
	scoreUpdatedUnix, lastUnix, nowUnix int64,
) (existed, insertedNew bool, total, windowBytes int64, totalEntries, windowEntries int, err error) {
	initScore := entry.HitScore
	if initScore <= 0 {
		initScore = 1.0
	}
	var (
		oldSize          int64
		oldSeg           string
		oldScore         float64
		oldScoreUpd      int64
		oldLastAccess    int64
		windowDelta      int64
		totalEntryDelta  int
		windowEntryDelta int
	)
	qErr := tx.QueryRowContext(ctx,
		`SELECT byte_size, segment, hit_score, score_updated_at, last_accessed_at
		 FROM tts_audio_cache WHERE cache_key = ?;`,
		entry.CacheKey,
	).Scan(&oldSize, &oldSeg, &oldScore, &oldScoreUpd, &oldLastAccess)
	switch {
	case qErr == nil:
		existed = true
		if oldSeg != AudioCacheSegmentMain {
			oldSeg = AudioCacheSegmentWindow
		}
		if oldScoreUpd == 0 {
			oldScoreUpd = oldLastAccess
		}
		bumped := decayedLFUScore(oldScore, oldScoreUpd, scoreUpdatedUnix) + 1.0
		if _, err = tx.ExecContext(ctx,
			`UPDATE tts_audio_cache
			 SET provider = ?, voice_id = ?, style_id = ?, speed_scale = ?, text_hash = ?,
			     opus_blob = ?, byte_size = ?, hit_score = ?, score_updated_at = ?, last_accessed_at = ?
			 WHERE cache_key = ?;`,
			entry.Provider, entry.VoiceID, entry.StyleID, entry.SpeedScale, entry.TextHash,
			entry.OpusBlob, entry.ByteSize, bumped, scoreUpdatedUnix, lastUnix, entry.CacheKey,
		); err != nil {
			return false, false, 0, 0, 0, 0, fmt.Errorf("update audio cache: %w", err)
		}
		if oldSeg == AudioCacheSegmentWindow {
			windowDelta = entry.ByteSize - oldSize
		}
	case errors.Is(qErr, sql.ErrNoRows):
		insertedNew = true
		totalEntryDelta = 1
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO tts_audio_cache
			   (cache_key, provider, voice_id, style_id, speed_scale, text_hash, opus_blob, byte_size,
			    segment, hit_score, score_updated_at, last_accessed_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			entry.CacheKey, entry.Provider, entry.VoiceID, entry.StyleID, entry.SpeedScale, entry.TextHash,
			entry.OpusBlob, entry.ByteSize, segment, initScore, scoreUpdatedUnix, lastUnix, nowUnix,
		); err != nil {
			return false, false, 0, 0, 0, 0, fmt.Errorf("insert audio cache: %w", err)
		}
		if segment == AudioCacheSegmentWindow {
			windowDelta = entry.ByteSize
			windowEntryDelta = 1
		}
	default:
		return false, false, 0, 0, 0, 0, fmt.Errorf("query existing audio cache: %w", qErr)
	}

	totalDelta := entry.ByteSize - oldSize
	if !existed {
		totalDelta = entry.ByteSize
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO tts_cache_meta (id, total_bytes, window_bytes, total_entries, window_entries)
		 VALUES (1, MAX(0, ?), MAX(0, ?), MAX(0, ?), MAX(0, ?))
		 ON CONFLICT(id) DO UPDATE SET
		   total_bytes = MAX(0, tts_cache_meta.total_bytes + ?),
		   window_bytes = MAX(0, tts_cache_meta.window_bytes + ?),
		   total_entries = MAX(0, tts_cache_meta.total_entries + ?),
		   window_entries = MAX(0, tts_cache_meta.window_entries + ?);`,
		totalDelta, windowDelta, totalEntryDelta, windowEntryDelta,
		totalDelta, windowDelta, totalEntryDelta, windowEntryDelta,
	); err != nil {
		return false, false, 0, 0, 0, 0, fmt.Errorf("update audio cache meta: %w", err)
	}
	if err = tx.QueryRowContext(ctx,
		`SELECT total_bytes, window_bytes, total_entries, window_entries FROM tts_cache_meta WHERE id = 1;`,
	).Scan(&total, &windowBytes, &totalEntries, &windowEntries); err != nil {
		return false, false, 0, 0, 0, 0, fmt.Errorf("read audio cache meta: %w", err)
	}
	return existed, insertedNew, total, windowBytes, totalEntries, windowEntries, nil
}

// trimWindowAndAdmitTx trims Window (20%) using LRU order and TinyLFU admission against Main (80%).
func (s *Store) trimWindowAndAdmitTx(ctx context.Context, tx *sql.Tx, st *cacheEvictionState) error {
	for st.overCap() && st.overWindowCap() && !st.winExhausted {
		batch, err := s.queryWindowBatch(ctx, tx, st.excludeKey, st.winHasCursor, st.winCurLast, st.winCurCreate, st.winCurKey)
		if err != nil {
			return fmt.Errorf("query window cache batch: %w", err)
		}
		if len(batch) < evictScanBatchSize {
			st.winExhausted = true
		}
		if len(batch) == 0 {
			break
		}
		for _, wc := range batch {
			st.winHasCursor = true
			st.winCurLast = wc.lastAccessedAt
			st.winCurCreate = wc.createdAt
			st.winCurKey = wc.key
			if !st.overCap() || !st.overWindowCap() {
				st.deferredWin = append(st.deferredWin, wc)
				continue
			}
			wc.decayedScore = decayedLFUScore(wc.hitScore, wc.scoreUpdatedAt, st.evalNowUnix)
			if st.maxBytes <= 0 || wc.byteSize <= st.mainBudget {
				if wc.decayedScore > 1.0 && st.canFitMain(wc.byteSize) {
					st.promoteWindow(wc)
					continue
				}
				if err := s.ensureColdMainCandidate(ctx, tx, st); err != nil {
					return err
				}
				if st.mainHeap.Len() > 0 && wc.decayedScore > st.mainHeap[0].decayedScore+1e-9 {
					victim := heap.Pop(&st.mainHeap).(cacheCandidate)
					st.markDeletedMain(victim)
					st.promoteWindow(wc)
					continue
				}
			}
			st.markDeletedWindow(wc)
		}
	}
	return nil
}

// evictMainToCapTx evicts lowest time-decayed LFU entries from Main (80%) while still over capacity.
func (s *Store) evictMainToCapTx(ctx context.Context, tx *sql.Tx, st *cacheEvictionState) error {
	for st.overCap() {
		if err := s.ensureColdMainCandidate(ctx, tx, st); err != nil {
			return err
		}
		if st.mainHeap.Len() == 0 {
			break
		}
		victim := heap.Pop(&st.mainHeap).(cacheCandidate)
		st.markDeletedMain(victim)
	}
	return nil
}

// evictWindowFallbackTx enforces the hard cap by evicting remaining Window entries (LRU).
func (s *Store) evictWindowFallbackTx(ctx context.Context, tx *sql.Tx, st *cacheEvictionState) error {
	for _, wc := range st.deferredWin {
		if !st.overCap() {
			break
		}
		st.markDeletedWindow(wc)
	}
	for st.overCap() && !st.winExhausted {
		batch, err := s.queryWindowBatch(ctx, tx, st.excludeKey, st.winHasCursor, st.winCurLast, st.winCurCreate, st.winCurKey)
		if err != nil {
			return fmt.Errorf("query fallback window batch: %w", err)
		}
		if len(batch) < evictScanBatchSize {
			st.winExhausted = true
		}
		if len(batch) == 0 {
			break
		}
		for _, wc := range batch {
			st.winHasCursor = true
			st.winCurLast = wc.lastAccessedAt
			st.winCurCreate = wc.createdAt
			st.winCurKey = wc.key
			if !st.overCap() {
				break
			}
			st.markDeletedWindow(wc)
		}
	}
	return nil
}

func (s *Store) applyEvictionBatchesTx(ctx context.Context, tx *sql.Tx, st *cacheEvictionState) error {
	if len(st.promotedSizes) > 0 {
		promotedKeys := make([]string, 0, len(st.promotedSizes))
		for k := range st.promotedSizes {
			promotedKeys = append(promotedKeys, k)
		}
		if err := execBatchIN(
			ctx, tx,
			`UPDATE tts_audio_cache SET segment = ? WHERE cache_key IN (`,
			`);`,
			[]any{AudioCacheSegmentMain},
			promotedKeys,
			evictDeleteBatchSize,
		); err != nil {
			return fmt.Errorf("batch promote audio cache: %w", err)
		}
	}
	if err := execBatchIN(
		ctx, tx,
		`DELETE FROM tts_audio_cache WHERE cache_key IN (`,
		`);`,
		nil,
		st.evictedKeys,
		evictDeleteBatchSize,
	); err != nil {
		return fmt.Errorf("batch evict audio cache: %w", err)
	}
	total := max(int64(0), st.total)
	windowBytes := max(int64(0), st.windowBytes)
	totalEntries := max(0, st.totalEntries)
	windowEntries := max(0, st.windowEntries)
	if _, err := tx.ExecContext(ctx,
		`UPDATE tts_cache_meta SET total_bytes = ?, window_bytes = ?, total_entries = ?, window_entries = ? WHERE id = 1;`,
		total, windowBytes, totalEntries, windowEntries,
	); err != nil {
		return fmt.Errorf("finalize audio cache meta: %w", err)
	}
	return nil
}

func (s *Store) updateInMemoryCacheState(
	cacheKey string,
	insertedNew bool,
	lastAccessed time.Time,
	touches map[string]pendingCacheTouch,
	evictedKeys []string,
) {
	s.cacheKeysMu.Lock()
	if insertedNew {
		s.addKnownCacheKeyLocked(cacheKey)
	}
	for _, k := range evictedKeys {
		s.removeKnownCacheKeyLocked(k)
	}
	s.cacheKeysMu.Unlock()

	s.touchMu.Lock()
	pruneRef := lastAccessed
	for k, pt := range touches {
		s.lastTouchSync[cacheKeyPrefix(k)] = pt.lastAccessed
		if pt.lastAccessed.After(pruneRef) {
			pruneRef = pt.lastAccessed
		}
	}
	s.lastTouchSync[cacheKeyPrefix(cacheKey)] = lastAccessed
	delete(s.pendingTouch, cacheKey)
	for _, k := range evictedKeys {
		delete(s.pendingTouch, k)
		delete(s.lastTouchSync, cacheKeyPrefix(k))
	}
	s.pruneTouchSyncLocked(pruneRef)
	s.touchMu.Unlock()
}
