package store

import (
	"container/heap"
	"context"
	"database/sql"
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
// never unconditionally on hit.
func (s *Store) GetAudioCache(ctx context.Context, cacheKey string, now time.Time) (*AudioCacheEntry, error) {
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

	// Buffer hit in memory and flush to SQLite writer at most once per 5-minute throttle window per key.
	var flushBatch map[string]pendingCacheTouch
	s.touchMu.Lock()
	pt := s.pendingTouch[cacheKey]
	pt.hits++
	if now.After(pt.lastAccessed) {
		pt.lastAccessed = now
	}
	s.pendingTouch[cacheKey] = pt
	lastSync := s.lastTouchSync[cacheKey]
	shouldFlush := (!lastSync.IsZero() && now.Sub(lastSync) >= audioCacheTouchThrottle) ||
		(lastSync.IsZero() && now.Sub(entry.LastAccessedAt) >= audioCacheTouchThrottle)
	if shouldFlush {
		flushBatch = map[string]pendingCacheTouch{cacheKey: pt}
		delete(s.pendingTouch, cacheKey)
	}
	s.touchMu.Unlock()

	if len(flushBatch) > 0 {
		if fErr := withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
			return s.flushCacheTouchesTx(ctx, tx, flushBatch)
		}); fErr != nil {
			s.restorePendingTouches(flushBatch)
		} else {
			s.touchMu.Lock()
			s.lastTouchSync[cacheKey] = flushBatch[cacheKey].lastAccessed
			s.touchMu.Unlock()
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
	for k, pt := range touches {
		s.lastTouchSync[k] = pt.lastAccessed
	}
	s.touchMu.Unlock()
	return nil
}

func (s *Store) flushCacheTouchesTx(ctx context.Context, tx *sql.Tx, touches map[string]pendingCacheTouch) error {
	if len(touches) == 0 {
		return nil
	}
	selStmt, err := tx.PrepareContext(ctx,
		`SELECT hit_score, score_updated_at, last_accessed_at FROM tts_audio_cache WHERE cache_key = ?;`,
	)
	if err != nil {
		return err
	}
	defer selStmt.Close()

	updStmt, err := tx.PrepareContext(ctx,
		`UPDATE tts_audio_cache SET last_accessed_at = ?, hit_score = ?, score_updated_at = ? WHERE cache_key = ?;`,
	)
	if err != nil {
		return err
	}
	defer updStmt.Close()

	for k, pt := range touches {
		if pt.hits <= 0 {
			continue
		}
		var curScore float64
		var curUpdated, curLastAccessed int64
		err := selStmt.QueryRowContext(ctx, k).Scan(&curScore, &curUpdated, &curLastAccessed)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if curUpdated == 0 {
			curUpdated = curLastAccessed
		}
		touchUnix := pt.lastAccessed.Unix()
		if touchUnix < curLastAccessed {
			touchUnix = curLastAccessed
		}
		newScore := decayedLFUScore(curScore, curUpdated, touchUnix) + float64(pt.hits)
		if _, err := updStmt.ExecContext(ctx, touchUnix, newScore, touchUnix, k); err != nil {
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
// and evicts lazily using indexed LIMIT batches + a min-heap (Window-LRU 20% + TinyLFU admission + Main LFU 80%).
func (s *Store) PutAudioCache(ctx context.Context, entry AudioCacheEntry, maxBytes int64) error {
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

	err := withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		var (
			oldSize        int64
			oldSeg         string
			oldScore       float64
			oldScoreUpd    int64
			oldLastAccess  int64
			existed        bool
			windowDelta    int64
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
		if maxBytes <= 0 || total <= maxBytes {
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

		windowBudget := maxBytes / 5
		if windowBudget < 1 {
			windowBudget = 1
		}
		mainBudget := maxBytes - windowBudget
		mainBytes := max(int64(0), total-windowBytes)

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
				return
			}
			evictedKeys = append(evictedKeys, v.key)
			mainBytes -= v.byteSize
			total -= v.byteSize
		}

		// Phase 1: Trim Window (20%) using LRU order and TinyLFU admission against Main (80%).
		for total > maxBytes && windowBytes > windowBudget && !winExhausted {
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
				if total <= maxBytes || windowBytes <= windowBudget {
					deferredWin = append(deferredWin, wc)
					continue
				}
				wc.decayedScore = decayedLFUScore(wc.hitScore, wc.scoreUpdatedAt, evalNowUnix)
				if wc.byteSize <= mainBudget {
					if wc.decayedScore > 1.0 && mainBytes+wc.byteSize <= mainBudget {
						promotedSizes[wc.key] = wc.byteSize
						wc.segment = AudioCacheSegmentMain
						windowBytes -= wc.byteSize
						mainBytes += wc.byteSize
						heap.Push(&mainHeap, wc)
						continue
					}
					if mainHeap.Len() == 0 && !mainExhausted {
						if err := refillMain(); err != nil {
							return err
						}
					}
					if mainHeap.Len() > 0 && wc.decayedScore > mainHeap[0].decayedScore+1e-9 {
						victim := heap.Pop(&mainHeap).(cacheCandidate)
						markDeletedMain(victim)
						promotedSizes[wc.key] = wc.byteSize
						wc.segment = AudioCacheSegmentMain
						windowBytes -= wc.byteSize
						mainBytes += wc.byteSize
						heap.Push(&mainHeap, wc)
						continue
					}
				}
				evictedKeys = append(evictedKeys, wc.key)
				windowBytes -= wc.byteSize
				total -= wc.byteSize
			}
		}

		// Phase 2: If still over maxBytes, evict lowest time-decayed LFU entries from Main (80%).
		for total > maxBytes {
			if mainHeap.Len() == 0 {
				if err := refillMain(); err != nil {
					return err
				}
				if mainHeap.Len() == 0 {
					break
				}
			}
			victim := heap.Pop(&mainHeap).(cacheCandidate)
			markDeletedMain(victim)
		}

		// Phase 3: Final hard-cap fallback — evict remaining Window entries (LRU).
		for _, wc := range deferredWin {
			if total <= maxBytes {
				break
			}
			evictedKeys = append(evictedKeys, wc.key)
			windowBytes -= wc.byteSize
			total -= wc.byteSize
		}
		for total > maxBytes && !winExhausted {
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
				if total <= maxBytes {
					break
				}
				evictedKeys = append(evictedKeys, wc.key)
				windowBytes -= wc.byteSize
				total -= wc.byteSize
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

	s.touchMu.Lock()
	for k, pt := range touches {
		s.lastTouchSync[k] = pt.lastAccessed
	}
	s.lastTouchSync[entry.CacheKey] = lastAccessed
	delete(s.pendingTouch, entry.CacheKey)
	for _, k := range evictedKeys {
		delete(s.pendingTouch, k)
		delete(s.lastTouchSync, k)
	}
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
	}
	var st TTSGuildSettings
	var autoRead, autoAssign int
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, default_provider, default_voice_id, auto_assign_openjtalk,
		        style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice, updated_at
		 FROM tts_guild_settings
		 WHERE guild_id = ?;`,
		guildID,
	).Scan(
		&st.GuildID, &st.DefaultProvider, &st.DefaultVoiceID, &autoAssign,
		&st.StyleID, &st.SpeedScale, &st.VolumePercent, &st.MaxChars, &autoRead, &updatedAt,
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
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_guild_settings
			   (guild_id, default_provider, default_voice_id, auto_assign_openjtalk,
			    style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id) DO UPDATE SET
			   default_provider = excluded.default_provider,
			   default_voice_id = excluded.default_voice_id,
			   auto_assign_openjtalk = excluded.auto_assign_openjtalk,
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   volume_percent = excluded.volume_percent,
			   max_chars = excluded.max_chars,
			   auto_read_text_in_voice = excluded.auto_read_text_in_voice,
			   updated_at = excluded.updated_at;`,
			st.GuildID, st.DefaultProvider, st.DefaultVoiceID, autoAssign,
			st.StyleID, st.SpeedScale, st.VolumePercent, st.MaxChars, autoRead, now.Unix(),
		)
		return err
	})
}

// GetTTSUserPref loads an exact (guildID, userID) preference (guildID == "" for global).
func (s *Store) GetTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error) {
	var pref TTSUserPref
	var alpha sql.NullFloat64
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, updated_at
		 FROM tts_user_prefs
		 WHERE guild_id = ? AND user_id = ?;`,
		guildID, userID,
	).Scan(
		&pref.GuildID, &pref.UserID, &pref.Provider, &pref.VoiceID, &pref.StyleID,
		&pref.SpeedScale, &pref.PitchScale, &alpha, &updatedAt,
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
	pref.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return &pref, nil
}

// ResolveTTSUserPref resolves a user's voice preference preferring (guildID, userID) over global ("", userID).
func (s *Store) ResolveTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error) {
	if guildID != "" {
		pref, err := s.GetTTSUserPref(ctx, guildID, userID)
		if err != nil {
			return nil, err
		}
		if pref != nil {
			return pref, nil
		}
	}
	return s.GetTTSUserPref(ctx, "", userID)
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
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_user_prefs
			   (guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id, user_id) DO UPDATE SET
			   provider = excluded.provider,
			   voice_id = excluded.voice_id,
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   pitch_scale = excluded.pitch_scale,
			   alpha_scale = excluded.alpha_scale,
			   updated_at = excluded.updated_at;`,
			pref.GuildID, pref.UserID, pref.Provider, pref.VoiceID, pref.StyleID,
			pref.SpeedScale, pref.PitchScale, alpha, now.Unix(),
		)
		return err
	})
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
