package store

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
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
	// stays strictly bounded (~1.1 MiB) even when many tiny audio chunks are cached.
	MaxTTSCacheEntries = 32768

	audioCacheTouchThrottle = 5 * time.Minute
	evictScanBatchSize      = 64
	evictDeleteBatchSize    = 500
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

// TTSGuildSettings holds per-guild TTS playback preferences in bots.db.
type TTSGuildSettings struct {
	GuildID             string
	DefaultProvider     string
	DefaultVoiceID      string
	AutoAssignOpenJTalk bool
	StyleID             int
	SpeedScale          float64
	VolumePercent       int
	MaxChars            int
	AutoReadTextInVoice bool
	ReadVCMembersOnly   bool
	AllowMemberDict     bool
	UpdatedAt           time.Time
}

// TTSUserPref holds per-user voice settings (global when GuildID == "", guild override otherwise).
type TTSUserPref struct {
	GuildID    string
	UserID     string
	Provider   string
	VoiceID    string
	StyleID    int
	SpeedScale float64
	PitchScale float64
	AlphaScale *float64
	IsAuto     bool
	UpdatedAt  time.Time
}

// TTSDictEntry holds a guild-scoped reading dictionary replacement rule.
type TTSDictEntry struct {
	GuildID     string
	EntryID     int64
	Pattern     string
	IsRegex     bool
	Replacement string
	Priority    int
	CreatedBy   string
	UpdatedAt   time.Time
}

// TTSDictionaryEntry defines a legacy PR #6 per-guild pronunciation replacement rule in bots.db.
type TTSDictionaryEntry struct {
	GuildID   string
	Pattern   string
	Reading   string
	IsRegex   bool
	CreatedBy string
	UpdatedAt time.Time
}

// SpeakerCatalogEntry holds a cached VOICEVOX speaker style row synced from voicevox-go.
type SpeakerCatalogEntry struct {
	StyleID     int
	SpeakerName string
	StyleName   string
	SpeakerUUID string
	UpdatedAt   time.Time
}

// TTSActiveSession records an active VC session persisted across graceful restarts.
type TTSActiveSession struct {
	GuildID        string
	VoiceChannelID string
	TextChannelID  string
	SavedAt        time.Time
}

// TTSCatalogMeta records the last synced embedded voicevox-go speaker catalog metadata.
type TTSCatalogMeta struct {
	VVMTier        string
	BinFingerprint string
	SyncedAt       time.Time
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
	defer rows.Close()

	keys := make(map[[16]byte]uint16)
	count := 0
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return err
		}
		p := cacheKeyPrefix(k)
		if keys[p] < math.MaxUint16 {
			keys[p]++
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}

	s.cacheKeysMu.Lock()
	s.knownCacheKeys = keys
	s.knownCacheEntries = count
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
	defer rows.Close()

	var batch []cacheCandidate
	for rows.Next() {
		var c cacheCandidate
		if err := rows.Scan(&c.key, &c.byteSize, &c.segment, &c.hitScore, &c.scoreUpdatedAt, &c.lastAccessedAt, &c.createdAt); err != nil {
			return nil, err
		}
		if c.scoreUpdatedAt == 0 {
			c.scoreUpdatedAt = c.lastAccessedAt
		}
		batch = append(batch, c)
	}
	return batch, rows.Err()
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
	defer rows.Close()

	var batch []cacheCandidate
	for rows.Next() {
		var c cacheCandidate
		if err := rows.Scan(&c.key, &c.byteSize, &c.segment, &c.hitScore, &c.scoreUpdatedAt, &c.lastAccessedAt, &c.createdAt); err != nil {
			return nil, err
		}
		if c.scoreUpdatedAt == 0 {
			c.scoreUpdatedAt = c.lastAccessedAt
		}
		batch = append(batch, c)
	}
	return batch, rows.Err()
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
	if entry.Provider == "" {
		entry.Provider = "voicevox"
	}
	segment := entry.Segment
	if segment != AudioCacheSegmentMain {
		segment = AudioCacheSegmentWindow
	}
	initScore := entry.HitScore
	if initScore <= 0 {
		initScore = 1.0
	}
	scoreUpdatedUnix := lastAccessed.Unix()
	if !entry.ScoreUpdatedAt.IsZero() {
		scoreUpdatedUnix = entry.ScoreUpdatedAt.Unix()
	}
	lastUnix := lastAccessed.Unix()
	nowUnix := now.Unix()

	var touches map[string]pendingCacheTouch
	var evictedKeys []string
	var insertedNew bool

	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	err := withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		var (
			oldSize       int64
			oldSeg        string
			oldScore      float64
			oldScoreUpd   int64
			oldLastAccess int64
			existed       bool
			windowDelta   int64
		)
		qErr := tx.QueryRowContext(ctx,
			`SELECT byte_size, segment, hit_score, score_updated_at, last_accessed_at
			 FROM tts_audio_cache WHERE cache_key = ?;`,
			entry.CacheKey,
		).Scan(&oldSize, &oldSeg, &oldScore, &oldScoreUpd, &oldLastAccess)
		if qErr == nil {
			existed = true
			if oldSeg != AudioCacheSegmentMain {
				oldSeg = AudioCacheSegmentWindow
			}
			if oldScoreUpd == 0 {
				oldScoreUpd = oldLastAccess
			}
			bumped := decayedLFUScore(oldScore, oldScoreUpd, scoreUpdatedUnix) + 1.0
			if _, err := tx.ExecContext(ctx,
				`UPDATE tts_audio_cache
				 SET provider = ?, voice_id = ?, style_id = ?, speed_scale = ?, text_hash = ?,
				     opus_blob = ?, byte_size = ?, hit_score = ?, score_updated_at = ?, last_accessed_at = ?
				 WHERE cache_key = ?;`,
				entry.Provider, entry.VoiceID, entry.StyleID, entry.SpeedScale, entry.TextHash,
				entry.OpusBlob, entry.ByteSize, bumped, scoreUpdatedUnix, lastUnix, entry.CacheKey,
			); err != nil {
				return fmt.Errorf("update audio cache: %w", err)
			}
			if oldSeg == AudioCacheSegmentWindow {
				windowDelta = entry.ByteSize - oldSize
			}
		} else if errors.Is(qErr, sql.ErrNoRows) {
			insertedNew = true
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO tts_audio_cache
				   (cache_key, provider, voice_id, style_id, speed_scale, text_hash, opus_blob, byte_size,
				    segment, hit_score, score_updated_at, last_accessed_at, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
				entry.CacheKey, entry.Provider, entry.VoiceID, entry.StyleID, entry.SpeedScale, entry.TextHash,
				entry.OpusBlob, entry.ByteSize, segment, initScore, scoreUpdatedUnix, lastUnix, nowUnix,
			); err != nil {
				return fmt.Errorf("insert audio cache: %w", err)
			}
			if segment == AudioCacheSegmentWindow {
				windowDelta = entry.ByteSize
			}
		} else {
			return fmt.Errorf("query existing audio cache: %w", qErr)
		}

		totalDelta := entry.ByteSize - oldSize
		if !existed {
			totalDelta = entry.ByteSize
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_cache_meta (id, total_bytes, window_bytes)
			 VALUES (1, MAX(0, ?), MAX(0, ?))
			 ON CONFLICT(id) DO UPDATE SET
			   total_bytes = MAX(0, tts_cache_meta.total_bytes + ?),
			   window_bytes = MAX(0, tts_cache_meta.window_bytes + ?);`,
			totalDelta, windowDelta, totalDelta, windowDelta,
		); err != nil {
			return fmt.Errorf("update audio cache meta: %w", err)
		}

		var total, windowBytes int64
		if err := tx.QueryRowContext(ctx,
			`SELECT total_bytes, window_bytes FROM tts_cache_meta WHERE id = 1;`,
		).Scan(&total, &windowBytes); err != nil {
			return fmt.Errorf("read audio cache meta: %w", err)
		}

		s.cacheKeysMu.RLock()
		projectedEntries := s.knownCacheEntries
		s.cacheKeysMu.RUnlock()
		if !existed {
			projectedEntries++
		}

		needByteEvict := maxBytes > 0 && total > maxBytes
		needEntryEvict := maxEntries > 0 && projectedEntries > maxEntries
		if !needByteEvict && !needEntryEvict {
			return nil
		}

		var totalEntries, windowEntries int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tts_audio_cache;`).Scan(&totalEntries); err != nil {
			return fmt.Errorf("count audio cache entries: %w", err)
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM tts_audio_cache WHERE segment = ?;`,
			AudioCacheSegmentWindow,
		).Scan(&windowEntries); err != nil {
			return fmt.Errorf("count window audio cache entries: %w", err)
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

		windowBudget := maxBytes / 5
		if windowBudget < 1 {
			windowBudget = 1
		}
		mainBudget := maxBytes - windowBudget
		mainBytes := max(int64(0), total-windowBytes)

		windowEntryBudget := maxEntries / 5
		if windowEntryBudget < 1 {
			windowEntryBudget = 1
		}
		mainEntryBudget := maxEntries - windowEntryBudget
		mainEntries := max(0, totalEntries-windowEntries)

		overCap := func() bool {
			return (maxBytes > 0 && total > maxBytes) || (maxEntries > 0 && totalEntries > maxEntries)
		}
		overWindowCap := func() bool {
			return (maxBytes > 0 && windowBytes > windowBudget) || (maxEntries > 0 && windowEntries > windowEntryBudget)
		}
		canFitMain := func(sz int64) bool {
			byteOK := maxBytes <= 0 || mainBytes+sz <= mainBudget
			entryOK := maxEntries <= 0 || mainEntries+1 <= mainEntryBudget
			return byteOK && entryOK
		}

		var (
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

			promotedSizes = make(map[string]int64)
			deferredWin   []cacheCandidate
		)
		heap.Init(&mainHeap)

		refillMain := func() error {
			if mainExhausted {
				return nil
			}
			batch, err := s.queryMainBatch(ctx, tx, entry.CacheKey, mainHasCursor, mainCurScore, mainCurLast, mainCurKey)
			if err != nil {
				return fmt.Errorf("query main cache batch: %w", err)
			}
			if len(batch) < evictScanBatchSize {
				mainExhausted = true
			}
			for _, mc := range batch {
				mainHasCursor = true
				mainCurScore = mc.hitScore
				mainCurLast = mc.lastAccessedAt
				mainCurKey = mc.key
				mc.decayedScore = decayedLFUScore(mc.hitScore, mc.scoreUpdatedAt, evalNowUnix)
				heap.Push(&mainHeap, mc)
			}
			return nil
		}

		markDeletedMain := func(v cacheCandidate) {
			if sz, wasPromoted := promotedSizes[v.key]; wasPromoted {
				delete(promotedSizes, v.key)
				evictedKeys = append(evictedKeys, v.key)
				mainBytes -= sz
				total -= sz
				mainEntries--
				totalEntries--
				return
			}
			evictedKeys = append(evictedKeys, v.key)
			mainBytes -= v.byteSize
			total -= v.byteSize
			mainEntries--
			totalEntries--
		}

		ensureColdMainCandidate := func() error {
			for !mainExhausted {
				if mainHasCursor && mainHeap.Len() > 0 {
					if _, promoted := promotedSizes[mainHeap[0].key]; !promoted {
						return nil
					}
				}
				if err := refillMain(); err != nil {
					return err
				}
			}
			return nil
		}

		// Phase 1: Trim Window (20%) using LRU order and TinyLFU admission against Main (80%).
		for overCap() && overWindowCap() && !winExhausted {
			batch, err := s.queryWindowBatch(ctx, tx, entry.CacheKey, winHasCursor, winCurLast, winCurCreate, winCurKey)
			if err != nil {
				return fmt.Errorf("query window cache batch: %w", err)
			}
			if len(batch) < evictScanBatchSize {
				winExhausted = true
			}
			if len(batch) == 0 {
				break
			}
			for _, wc := range batch {
				winHasCursor = true
				winCurLast = wc.lastAccessedAt
				winCurCreate = wc.createdAt
				winCurKey = wc.key
				if !overCap() || !overWindowCap() {
					deferredWin = append(deferredWin, wc)
					continue
				}
				wc.decayedScore = decayedLFUScore(wc.hitScore, wc.scoreUpdatedAt, evalNowUnix)
				if maxBytes <= 0 || wc.byteSize <= mainBudget {
					if wc.decayedScore > 1.0 && canFitMain(wc.byteSize) {
						promotedSizes[wc.key] = wc.byteSize
						wc.segment = AudioCacheSegmentMain
						windowBytes -= wc.byteSize
						mainBytes += wc.byteSize
						windowEntries--
						mainEntries++
						heap.Push(&mainHeap, wc)
						continue
					}
					if err := ensureColdMainCandidate(); err != nil {
						return err
					}
					if mainHeap.Len() > 0 && wc.decayedScore > mainHeap[0].decayedScore+1e-9 {
						victim := heap.Pop(&mainHeap).(cacheCandidate)
						markDeletedMain(victim)
						promotedSizes[wc.key] = wc.byteSize
						wc.segment = AudioCacheSegmentMain
						windowBytes -= wc.byteSize
						mainBytes += wc.byteSize
						windowEntries--
						mainEntries++
						heap.Push(&mainHeap, wc)
						continue
					}
				}
				evictedKeys = append(evictedKeys, wc.key)
				windowBytes -= wc.byteSize
				total -= wc.byteSize
				windowEntries--
				totalEntries--
			}
		}

		// Phase 2: If still over capacity, evict lowest time-decayed LFU entries from Main (80%).
		for overCap() {
			if err := ensureColdMainCandidate(); err != nil {
				return err
			}
			if mainHeap.Len() == 0 {
				break
			}
			victim := heap.Pop(&mainHeap).(cacheCandidate)
			markDeletedMain(victim)
		}

		// Phase 3: Final hard-cap fallback — evict remaining Window entries (LRU).
		for _, wc := range deferredWin {
			if !overCap() {
				break
			}
			evictedKeys = append(evictedKeys, wc.key)
			windowBytes -= wc.byteSize
			total -= wc.byteSize
			windowEntries--
			totalEntries--
		}
		for overCap() && !winExhausted {
			batch, err := s.queryWindowBatch(ctx, tx, entry.CacheKey, winHasCursor, winCurLast, winCurCreate, winCurKey)
			if err != nil {
				return fmt.Errorf("query fallback window batch: %w", err)
			}
			if len(batch) < evictScanBatchSize {
				winExhausted = true
			}
			if len(batch) == 0 {
				break
			}
			for _, wc := range batch {
				winHasCursor = true
				winCurLast = wc.lastAccessedAt
				winCurCreate = wc.createdAt
				winCurKey = wc.key
				if !overCap() {
					break
				}
				evictedKeys = append(evictedKeys, wc.key)
				windowBytes -= wc.byteSize
				total -= wc.byteSize
				windowEntries--
				totalEntries--
			}
		}

		if len(promotedSizes) > 0 {
			promotedKeys := make([]string, 0, len(promotedSizes))
			for k := range promotedSizes {
				promotedKeys = append(promotedKeys, k)
			}
			for i := 0; i < len(promotedKeys); i += evictDeleteBatchSize {
				end := min(i+evictDeleteBatchSize, len(promotedKeys))
				batch := promotedKeys[i:end]
				placeholders := strings.Repeat("?,", len(batch))
				placeholders = placeholders[:len(placeholders)-1]
				args := make([]any, len(batch)+1)
				args[0] = AudioCacheSegmentMain
				for j, k := range batch {
					args[j+1] = k
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE tts_audio_cache SET segment = ? WHERE cache_key IN (`+placeholders+`);`,
					args...,
				); err != nil {
					return fmt.Errorf("batch promote audio cache: %w", err)
				}
			}
		}

		for i := 0; i < len(evictedKeys); i += evictDeleteBatchSize {
			end := min(i+evictDeleteBatchSize, len(evictedKeys))
			batch := evictedKeys[i:end]
			placeholders := strings.Repeat("?,", len(batch))
			placeholders = placeholders[:len(placeholders)-1]
			args := make([]any, len(batch))
			for j, k := range batch {
				args[j] = k
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM tts_audio_cache WHERE cache_key IN (`+placeholders+`);`,
				args...,
			); err != nil {
				return fmt.Errorf("batch evict audio cache: %w", err)
			}
		}

		if total < 0 {
			total = 0
		}
		if windowBytes < 0 {
			windowBytes = 0
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tts_cache_meta SET total_bytes = ?, window_bytes = ? WHERE id = 1;`,
			total, windowBytes,
		); err != nil {
			return fmt.Errorf("finalize audio cache meta: %w", err)
		}
		return nil
	})
	if err != nil {
		s.restorePendingTouches(touches)
		return err
	}

	s.cacheKeysMu.Lock()
	if insertedNew {
		s.addKnownCacheKeyLocked(entry.CacheKey)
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
	s.lastTouchSync[cacheKeyPrefix(entry.CacheKey)] = lastAccessed
	delete(s.pendingTouch, entry.CacheKey)
	for _, k := range evictedKeys {
		delete(s.pendingTouch, k)
		delete(s.lastTouchSync, cacheKeyPrefix(k))
	}
	s.pruneTouchSyncLocked(pruneRef)
	s.touchMu.Unlock()
	return nil
}

// GetTTSGuildSettings loads guild TTS settings, returning defaults if not explicitly configured.
func (s *Store) GetTTSGuildSettings(ctx context.Context, guildID string) (TTSGuildSettings, error) {
	def := TTSGuildSettings{
		GuildID:             guildID,
		DefaultProvider:     "openjtalk",
		DefaultVoiceID:      "mei_normal",
		AutoAssignOpenJTalk: false,
		StyleID:             3, // ずんだもん（ノーマル）
		SpeedScale:          1.0,
		VolumePercent:       100,
		MaxChars:            90,
		AutoReadTextInVoice: true,
		ReadVCMembersOnly:   false,
		AllowMemberDict:     true,
	}
	var st TTSGuildSettings
	var autoRead, autoAssign, readVCMembersOnly, allowMemberDict int
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, default_provider, default_voice_id, auto_assign_openjtalk,
		        style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice,
		        read_vc_members_only, allow_member_dict, updated_at
		 FROM tts_guild_settings
		 WHERE guild_id = ?;`,
		guildID,
	).Scan(
		&st.GuildID, &st.DefaultProvider, &st.DefaultVoiceID, &autoAssign,
		&st.StyleID, &st.SpeedScale, &st.VolumePercent, &st.MaxChars, &autoRead,
		&readVCMembersOnly, &allowMemberDict, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return TTSGuildSettings{}, fmt.Errorf("get tts guild settings: %w", err)
	}
	if st.DefaultProvider == "" {
		st.DefaultProvider = "openjtalk"
	}
	if st.DefaultVoiceID == "" {
		st.DefaultVoiceID = "mei_normal"
	}
	if st.VolumePercent <= 0 {
		st.VolumePercent = 100
	}
	if st.MaxChars <= 0 {
		st.MaxChars = 90
	}
	st.AutoAssignOpenJTalk = autoAssign != 0
	st.AutoReadTextInVoice = autoRead != 0
	st.ReadVCMembersOnly = readVCMembersOnly != 0
	st.AllowMemberDict = allowMemberDict != 0
	st.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return st, nil
}

// UpsertTTSGuildSettings saves guild TTS settings.
func (s *Store) UpsertTTSGuildSettings(ctx context.Context, st TTSGuildSettings) error {
	now := st.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if st.DefaultProvider == "" {
		st.DefaultProvider = "openjtalk"
	}
	if st.DefaultVoiceID == "" {
		st.DefaultVoiceID = "mei_normal"
	}
	if st.VolumePercent <= 0 {
		st.VolumePercent = 100
	}
	if st.MaxChars <= 0 {
		st.MaxChars = 90
	}
	autoAssign := 0
	if st.AutoAssignOpenJTalk {
		autoAssign = 1
	}
	autoRead := 0
	if st.AutoReadTextInVoice {
		autoRead = 1
	}
	readVCMembersOnly := 0
	if st.ReadVCMembersOnly {
		readVCMembersOnly = 1
	}
	allowMemberDict := 0
	if st.AllowMemberDict {
		allowMemberDict = 1
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_guild_settings
			   (guild_id, default_provider, default_voice_id, auto_assign_openjtalk,
			    style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice,
			    read_vc_members_only, allow_member_dict, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id) DO UPDATE SET
			   default_provider = excluded.default_provider,
			   default_voice_id = excluded.default_voice_id,
			   auto_assign_openjtalk = excluded.auto_assign_openjtalk,
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   volume_percent = excluded.volume_percent,
			   max_chars = excluded.max_chars,
			   auto_read_text_in_voice = excluded.auto_read_text_in_voice,
			   read_vc_members_only = excluded.read_vc_members_only,
			   allow_member_dict = excluded.allow_member_dict,
			   updated_at = excluded.updated_at;`,
			st.GuildID, st.DefaultProvider, st.DefaultVoiceID, autoAssign,
			st.StyleID, st.SpeedScale, st.VolumePercent, st.MaxChars, autoRead,
			readVCMembersOnly, allowMemberDict, now.Unix(),
		)
		return err
	})
}

// GetTTSUserPref loads an exact (guildID, userID) preference (guildID == "" for global).
func (s *Store) GetTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error) {
	var pref TTSUserPref
	var alpha sql.NullFloat64
	var isAuto int
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at
		 FROM tts_user_prefs
		 WHERE guild_id = ? AND user_id = ?;`,
		guildID, userID,
	).Scan(
		&pref.GuildID, &pref.UserID, &pref.Provider, &pref.VoiceID, &pref.StyleID,
		&pref.SpeedScale, &pref.PitchScale, &alpha, &isAuto, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get tts user pref: %w", err)
	}
	if alpha.Valid {
		v := alpha.Float64
		pref.AlphaScale = &v
	}
	pref.IsAuto = isAuto != 0
	pref.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return &pref, nil
}

// ResolveTTSUserPref resolves a user's voice preference in priority order:
// manual guild override > manual global pref > auto-assigned guild pref.
func (s *Store) ResolveTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error) {
	if guildID == "" {
		return s.GetTTSUserPref(ctx, "", userID)
	}
	var pref TTSUserPref
	var alpha sql.NullFloat64
	var isAuto int
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at
		 FROM tts_user_prefs
		 WHERE user_id = ? AND guild_id IN (?, '')
		 ORDER BY is_auto ASC, (guild_id = ?) DESC
		 LIMIT 1;`,
		userID, guildID, guildID,
	).Scan(
		&pref.GuildID, &pref.UserID, &pref.Provider, &pref.VoiceID, &pref.StyleID,
		&pref.SpeedScale, &pref.PitchScale, &alpha, &isAuto, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve tts user pref: %w", err)
	}
	if alpha.Valid {
		v := alpha.Float64
		pref.AlphaScale = &v
	}
	pref.IsAuto = isAuto != 0
	pref.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return &pref, nil
}

// UpsertTTSUserPref creates or updates a user voice preference.
func (s *Store) UpsertTTSUserPref(ctx context.Context, pref TTSUserPref) error {
	now := pref.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var alpha sql.NullFloat64
	if pref.AlphaScale != nil {
		alpha = sql.NullFloat64{Float64: *pref.AlphaScale, Valid: true}
	}
	isAuto := 0
	if pref.IsAuto {
		isAuto = 1
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_user_prefs
			   (guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id, user_id) DO UPDATE SET
			   provider = excluded.provider,
			   voice_id = excluded.voice_id,
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   pitch_scale = excluded.pitch_scale,
			   alpha_scale = excluded.alpha_scale,
			   is_auto = excluded.is_auto,
			   updated_at = excluded.updated_at;`,
			pref.GuildID, pref.UserID, pref.Provider, pref.VoiceID, pref.StyleID,
			pref.SpeedScale, pref.PitchScale, alpha, isAuto, now.Unix(),
		)
		return err
	})
}

// InsertTTSUserPrefIfAbsent atomically inserts pref only when (guild_id, user_id) does not exist.
// Returns true if a new row was inserted.
func (s *Store) InsertTTSUserPrefIfAbsent(ctx context.Context, pref TTSUserPref) (bool, error) {
	now := pref.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var alpha sql.NullFloat64
	if pref.AlphaScale != nil {
		alpha = sql.NullFloat64{Float64: *pref.AlphaScale, Valid: true}
	}
	isAuto := 0
	if pref.IsAuto {
		isAuto = 1
	}
	var inserted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO tts_user_prefs
			   (guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			pref.GuildID, pref.UserID, pref.Provider, pref.VoiceID, pref.StyleID,
			pref.SpeedScale, pref.PitchScale, alpha, isAuto, now.Unix(),
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		inserted = n > 0
		return nil
	})
	return inserted, err
}

// ListGuildUserPrefs returns all guild-scoped user voice preferences for guildID.
func (s *Store) ListGuildUserPrefs(ctx context.Context, guildID string) ([]TTSUserPref, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at
		 FROM tts_user_prefs
		 WHERE guild_id = ?;`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("list guild user prefs: %w", err)
	}
	defer rows.Close()

	var out []TTSUserPref
	for rows.Next() {
		var p TTSUserPref
		var alpha sql.NullFloat64
		var isAuto int
		var updatedAt int64
		if err := rows.Scan(
			&p.GuildID, &p.UserID, &p.Provider, &p.VoiceID, &p.StyleID,
			&p.SpeedScale, &p.PitchScale, &alpha, &isAuto, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan guild user pref: %w", err)
		}
		if alpha.Valid {
			v := alpha.Float64
			p.AlphaScale = &v
		}
		p.IsAuto = isAuto != 0
		p.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteTTSUserPref deletes an exact (guildID, userID) preference.
func (s *Store) DeleteTTSUserPref(ctx context.Context, guildID, userID string) (bool, error) {
	var deleted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM tts_user_prefs WHERE guild_id = ? AND user_id = ?;`,
			guildID, userID,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		deleted = n > 0
		return nil
	})
	return deleted, err
}

// DeleteAllTTSUserPrefs deletes both guild override (guildID, userID) and global ("", userID) preferences.
func (s *Store) DeleteAllTTSUserPrefs(ctx context.Context, guildID, userID string) (int64, error) {
	var deleted int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM tts_user_prefs WHERE user_id = ? AND (guild_id = ? OR guild_id = '');`,
			userID, guildID,
		)
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		return err
	})
	return deleted, err
}

// ListTTSDictEntries returns dictionary rules for guildID ordered by priority DESC, entry_id ASC.
func (s *Store) ListTTSDictEntries(ctx context.Context, guildID string) ([]TTSDictEntry, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, entry_id, pattern, is_regex, replacement, priority, created_by, updated_at
		 FROM tts_dict_entries
		 WHERE guild_id = ?
		 ORDER BY priority DESC, entry_id ASC;`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("list tts dict entries: %w", err)
	}
	defer rows.Close()

	var out []TTSDictEntry
	for rows.Next() {
		var e TTSDictEntry
		var isRegex int
		var updatedAt int64
		if err := rows.Scan(&e.GuildID, &e.EntryID, &e.Pattern, &isRegex, &e.Replacement, &e.Priority, &e.CreatedBy, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan tts dict entry: %w", err)
		}
		e.IsRegex = isRegex != 0
		e.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountTTSDictEntries returns the number of dictionary rules registered for guildID.
func (s *Store) CountTTSDictEntries(ctx context.Context, guildID string) (int, error) {
	var count int
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tts_dict_entries WHERE guild_id = ?;`,
		guildID,
	).Scan(&count)
	return count, err
}

// UpsertTTSDictEntry inserts or updates a guild dictionary rule and returns the persisted row including EntryID.
func (s *Store) UpsertTTSDictEntry(ctx context.Context, entry TTSDictEntry) (TTSDictEntry, error) {
	now := entry.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	isRegex := 0
	if entry.IsRegex {
		isRegex = 1
	}
	saved := entry
	saved.UpdatedAt = now
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_dict_entries (guild_id, pattern, is_regex, replacement, priority, created_by, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id, pattern, is_regex) DO UPDATE SET
			   replacement = excluded.replacement,
			   priority = excluded.priority,
			   created_by = excluded.created_by,
			   updated_at = excluded.updated_at;`,
			entry.GuildID, entry.Pattern, isRegex, entry.Replacement, entry.Priority, entry.CreatedBy, now.Unix(),
		); err != nil {
			return fmt.Errorf("upsert tts dict entry: %w", err)
		}
		return tx.QueryRowContext(ctx,
			`SELECT entry_id FROM tts_dict_entries WHERE guild_id = ? AND pattern = ? AND is_regex = ?;`,
			entry.GuildID, entry.Pattern, isRegex,
		).Scan(&saved.EntryID)
	})
	if err != nil {
		return TTSDictEntry{}, err
	}
	return saved, nil
}

// DeleteTTSDictEntry deletes a dictionary rule scoped to guildID.
func (s *Store) DeleteTTSDictEntry(ctx context.Context, guildID string, entryID int64) (bool, error) {
	var deleted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM tts_dict_entries WHERE guild_id = ? AND entry_id = ?;`,
			guildID, entryID,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		deleted = n > 0
		return nil
	})
	return deleted, err
}

// ListSpeakerCatalog returns all cached VOICEVOX speaker styles ordered by style_id ASC.
func (s *Store) ListSpeakerCatalog(ctx context.Context) ([]SpeakerCatalogEntry, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT style_id, speaker_name, style_name, speaker_uuid, updated_at
		 FROM tts_speaker_catalog
		 ORDER BY style_id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("list speaker catalog: %w", err)
	}
	defer rows.Close()

	var out []SpeakerCatalogEntry
	for rows.Next() {
		var e SpeakerCatalogEntry
		var updatedAt int64
		if err := rows.Scan(&e.StyleID, &e.SpeakerName, &e.StyleName, &e.SpeakerUUID, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan speaker catalog: %w", err)
		}
		e.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReplaceSpeakerCatalog atomically replaces the persisted VOICEVOX speaker catalog snapshot.
func (s *Store) ReplaceSpeakerCatalog(ctx context.Context, entries []SpeakerCatalogEntry, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tts_speaker_catalog;`); err != nil {
			return fmt.Errorf("clear speaker catalog: %w", err)
		}
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO tts_speaker_catalog (style_id, speaker_name, style_name, speaker_uuid, updated_at)
			 VALUES (?, ?, ?, ?, ?);`,
		)
		if err != nil {
			return fmt.Errorf("prepare speaker catalog insert: %w", err)
		}
		defer stmt.Close()
		for _, e := range entries {
			if _, err := stmt.ExecContext(ctx, e.StyleID, e.SpeakerName, e.StyleName, e.SpeakerUUID, ts); err != nil {
				return fmt.Errorf("insert speaker style %d: %w", e.StyleID, err)
			}
		}
		return nil
	})
}

// UpsertTTSDictionaryEntry adds or updates a legacy PR #6 per-guild pronunciation replacement rule.
func (s *Store) UpsertTTSDictionaryEntry(ctx context.Context, entry TTSDictionaryEntry) error {
	now := entry.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	isRegex := 0
	if entry.IsRegex {
		isRegex = 1
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_dictionary (guild_id, pattern, reading, is_regex, created_by, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id, pattern) DO UPDATE SET
			   reading = excluded.reading,
			   is_regex = excluded.is_regex,
			   created_by = excluded.created_by,
			   updated_at = excluded.updated_at;`,
			entry.GuildID, entry.Pattern, entry.Reading, isRegex, entry.CreatedBy, now.Unix(),
		)
		return err
	})
}

// DeleteTTSDictionaryEntry deletes a legacy PR #6 dictionary rule for guildID.
func (s *Store) DeleteTTSDictionaryEntry(ctx context.Context, guildID, pattern string) (bool, error) {
	var deleted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM tts_dictionary WHERE guild_id = ? AND pattern = ?;`,
			guildID, pattern,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		deleted = n > 0
		return nil
	})
	return deleted, err
}

// ListTTSDictionary returns legacy PR #6 pronunciation rules for guildID.
func (s *Store) ListTTSDictionary(ctx context.Context, guildID string) ([]TTSDictionaryEntry, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, pattern, reading, is_regex, created_by, updated_at
		 FROM tts_dictionary
		 WHERE guild_id = ?
		 ORDER BY is_regex ASC, LENGTH(pattern) DESC, pattern ASC;`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("list tts dictionary: %w", err)
	}
	defer rows.Close()

	var out []TTSDictionaryEntry
	for rows.Next() {
		var e TTSDictionaryEntry
		var isRegexInt int
		var upd int64
		if err := rows.Scan(&e.GuildID, &e.Pattern, &e.Reading, &isRegexInt, &e.CreatedBy, &upd); err != nil {
			return nil, fmt.Errorf("scan tts dictionary: %w", err)
		}
		e.IsRegex = isRegexInt != 0
		e.UpdatedAt = time.Unix(upd, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountTTSDictionary returns the number of legacy PR #6 dictionary entries configured for guildID.
func (s *Store) CountTTSDictionary(ctx context.Context, guildID string) (int, error) {
	var count int
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tts_dictionary WHERE guild_id = ?;`,
		guildID,
	).Scan(&count)
	return count, err
}

// SaveTTSActiveSessions atomically replaces persisted active VC sessions on graceful shutdown.
func (s *Store) SaveTTSActiveSessions(ctx context.Context, sessions []TTSActiveSession) error {
	nowUnix := time.Now().UTC().Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tts_active_sessions;`); err != nil {
			return fmt.Errorf("clear tts_active_sessions: %w", err)
		}
		if len(sessions) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO tts_active_sessions (guild_id, voice_channel_id, text_channel_id, saved_at)
			 VALUES (?, ?, ?, ?);`,
		)
		if err != nil {
			return fmt.Errorf("prepare tts_active_sessions insert: %w", err)
		}
		defer stmt.Close()
		for _, sess := range sessions {
			ts := nowUnix
			if !sess.SavedAt.IsZero() {
				ts = sess.SavedAt.UTC().Unix()
			}
			if _, err := stmt.ExecContext(ctx, sess.GuildID, sess.VoiceChannelID, sess.TextChannelID, ts); err != nil {
				return fmt.Errorf("insert active session %s: %w", sess.GuildID, err)
			}
		}
		return nil
	})
}

// DeleteTTSActiveSession deletes any persisted active VC session for guildID.
func (s *Store) DeleteTTSActiveSession(ctx context.Context, guildID string) error {
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM tts_active_sessions WHERE guild_id = ?;`, guildID)
		return err
	})
}

// PopTTSActiveSession atomically deletes and returns the saved active VC session for guildID.
func (s *Store) PopTTSActiveSession(ctx context.Context, guildID string) (*TTSActiveSession, error) {
	var sess TTSActiveSession
	var savedAt int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`DELETE FROM tts_active_sessions
			 WHERE guild_id = ?
			 RETURNING guild_id, voice_channel_id, text_channel_id, saved_at;`,
			guildID,
		).Scan(&sess.GuildID, &sess.VoiceChannelID, &sess.TextChannelID, &savedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pop tts active session: %w", err)
	}
	sess.SavedAt = time.Unix(savedAt, 0).UTC()
	return &sess, nil
}

// ListTTSActiveSessions returns all currently persisted active VC sessions.
func (s *Store) ListTTSActiveSessions(ctx context.Context) ([]TTSActiveSession, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, voice_channel_id, text_channel_id, saved_at
		 FROM tts_active_sessions
		 ORDER BY guild_id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("list tts active sessions: %w", err)
	}
	defer rows.Close()

	var out []TTSActiveSession
	for rows.Next() {
		var sess TTSActiveSession
		var savedAt int64
		if err := rows.Scan(&sess.GuildID, &sess.VoiceChannelID, &sess.TextChannelID, &savedAt); err != nil {
			return nil, fmt.Errorf("scan tts active session: %w", err)
		}
		sess.SavedAt = time.Unix(savedAt, 0).UTC()
		out = append(out, sess)
	}
	return out, rows.Err()
}

// GetTTSCatalogMeta loads the last synced embedded voicevox-go catalog metadata.
func (s *Store) GetTTSCatalogMeta(ctx context.Context) (*TTSCatalogMeta, error) {
	var meta TTSCatalogMeta
	var syncedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT vvm_tier, bin_fingerprint, synced_at
		 FROM tts_catalog_meta
		 WHERE id = 1;`,
	).Scan(&meta.VVMTier, &meta.BinFingerprint, &syncedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get tts catalog meta: %w", err)
	}
	meta.SyncedAt = time.Unix(syncedAt, 0).UTC()
	return &meta, nil
}

// UpsertTTSCatalogMeta writes the embedded voicevox-go catalog metadata singleton row.
func (s *Store) UpsertTTSCatalogMeta(ctx context.Context, meta TTSCatalogMeta) error {
	now := meta.SyncedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_catalog_meta (id, vvm_tier, bin_fingerprint, synced_at)
			 VALUES (1, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
			   vvm_tier = excluded.vvm_tier,
			   bin_fingerprint = excluded.bin_fingerprint,
			   synced_at = excluded.synced_at;`,
			meta.VVMTier, meta.BinFingerprint, now.Unix(),
		)
		return err
	})
}

// ReplaceSpeakerCatalogWithMeta atomically replaces tts_speaker_catalog and updates tts_catalog_meta.
func (s *Store) ReplaceSpeakerCatalogWithMeta(ctx context.Context, entries []SpeakerCatalogEntry, meta TTSCatalogMeta) error {
	now := meta.SyncedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tts_speaker_catalog;`); err != nil {
			return fmt.Errorf("clear speaker catalog: %w", err)
		}
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO tts_speaker_catalog (style_id, speaker_name, style_name, speaker_uuid, updated_at)
			 VALUES (?, ?, ?, ?, ?);`,
		)
		if err != nil {
			return fmt.Errorf("prepare speaker catalog insert: %w", err)
		}
		defer stmt.Close()
		for _, e := range entries {
			if _, err := stmt.ExecContext(ctx, e.StyleID, e.SpeakerName, e.StyleName, e.SpeakerUUID, ts); err != nil {
				return fmt.Errorf("insert speaker style %d: %w", e.StyleID, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_catalog_meta (id, vvm_tier, bin_fingerprint, synced_at)
			 VALUES (1, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
			   vvm_tier = excluded.vvm_tier,
			   bin_fingerprint = excluded.bin_fingerprint,
			   synced_at = excluded.synced_at;`,
			meta.VVMTier, meta.BinFingerprint, ts,
		); err != nil {
			return fmt.Errorf("upsert tts catalog meta: %w", err)
		}
		return nil
	})
}
