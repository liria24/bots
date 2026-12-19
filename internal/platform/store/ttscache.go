package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	audioCacheTouchThrottle = 5 * time.Minute
	lfuHalfLifeSeconds      = 7.0 * 24 * 3600
	evictDeleteBatchSize    = 500
)

// AudioCacheEntry represents a cached TTS Opus utterance in tts_cache.db.
// OpusBlob stores 4-byte little-endian length-prefixed Opus frames compatible with voice.NewOpusReader.
type AudioCacheEntry struct {
	CacheKey       string
	StyleID        int
	SpeedScale     float64
	TextHash       string
	OpusBlob       []byte
	ByteSize       int64
	HitScore       float64
	ScoreUpdatedAt time.Time
	LastAccessedAt time.Time
	CreatedAt      time.Time
}

// TTSGuildSettings holds per-guild TTS playback preferences in bots.db.
type TTSGuildSettings struct {
	GuildID             string
	StyleID             int
	SpeedScale          float64
	VolumePercent       int
	MaxChars            int
	AutoReadTextInVoice bool
	UpdatedAt           time.Time
}

// TTSDictionaryEntry defines a per-guild pronunciation replacement rule in bots.db.
type TTSDictionaryEntry struct {
	GuildID   string
	Pattern   string
	Reading   string
	IsRegex   bool
	CreatedBy string
	UpdatedAt time.Time
}

func decayedLFUScore(score float64, updatedAtUnix, nowUnix int64) float64 {
	if score <= 0 {
		score = 1.0
	}
	if updatedAtUnix <= 0 || nowUnix <= updatedAtUnix {
		return score
	}
	dt := float64(nowUnix - updatedAtUnix)
	return score * math.Pow(0.5, dt/lfuHalfLifeSeconds)
}

// GetAudioCache looks up a cached Opus blob by cacheKey and records a throttled hit/LRU update.
func (s *Store) GetAudioCache(ctx context.Context, cacheKey string, now time.Time) (*AudioCacheEntry, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var entry AudioCacheEntry
	var scoreUpdatedAt, lastAccessed, createdAt int64
	err := s.ttsCache.reader.QueryRowContext(ctx,
		`SELECT cache_key, style_id, speed_scale, text_hash, opus_blob, byte_size,
		        hit_score, score_updated_at, last_accessed_at, created_at
		 FROM tts_audio_cache
		 WHERE cache_key = ?;`,
		cacheKey,
	).Scan(
		&entry.CacheKey, &entry.StyleID, &entry.SpeedScale, &entry.TextHash,
		&entry.OpusBlob, &entry.ByteSize, &entry.HitScore, &scoreUpdatedAt,
		&lastAccessed, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get audio cache: %w", err)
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

// PutAudioCache stores an Opus blob, tracks total bytes in O(1), and evicts using
// Window-LRU (20% most recently accessed protected) + 7-day time-decayed LFU (80% main pool).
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
	initScore := entry.HitScore
	if initScore <= 0 {
		initScore = 1.0
	}
	scoreUpdatedUnix := lastAccessed.Unix()
	if !entry.ScoreUpdatedAt.IsZero() {
		scoreUpdatedUnix = entry.ScoreUpdatedAt.Unix()
	}

	var touches map[string]pendingCacheTouch
	var evictedKeys []string

	err := withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		var oldSize int64
		qErr := tx.QueryRowContext(ctx, `SELECT byte_size FROM tts_audio_cache WHERE cache_key = ?;`, entry.CacheKey).Scan(&oldSize)
		if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("query existing audio cache size: %w", qErr)
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_audio_cache
			   (cache_key, style_id, speed_scale, text_hash, opus_blob, byte_size, hit_score, score_updated_at, last_accessed_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(cache_key) DO UPDATE SET
			   opus_blob = excluded.opus_blob,
			   byte_size = excluded.byte_size,
			   hit_score = tts_audio_cache.hit_score + 1.0,
			   score_updated_at = excluded.score_updated_at,
			   last_accessed_at = excluded.last_accessed_at;`,
			entry.CacheKey, entry.StyleID, entry.SpeedScale, entry.TextHash,
			entry.OpusBlob, entry.ByteSize, initScore, scoreUpdatedUnix, lastAccessed.Unix(), now.Unix(),
		); err != nil {
			return fmt.Errorf("insert audio cache: %w", err)
		}

		delta := entry.ByteSize - oldSize
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_cache_meta (id, total_bytes)
			 VALUES (1, MAX(0, ?))
			 ON CONFLICT(id) DO UPDATE SET
			   total_bytes = MAX(0, tts_cache_meta.total_bytes + ?);`,
			delta, delta,
		); err != nil {
			return fmt.Errorf("update audio cache meta: %w", err)
		}

		var total int64
		if err := tx.QueryRowContext(ctx, `SELECT total_bytes FROM tts_cache_meta WHERE id = 1;`).Scan(&total); err != nil {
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

		type cacheCandidate struct {
			key            string
			byteSize       int64
			hitScore       float64
			scoreUpdatedAt int64
			lastAccessedAt int64
			createdAt      int64
			decayedScore   float64
		}

		rows, err := tx.QueryContext(ctx,
			`SELECT cache_key, byte_size, hit_score, score_updated_at, last_accessed_at, created_at
			 FROM tts_audio_cache
			 WHERE cache_key != ?
			 ORDER BY last_accessed_at DESC, created_at DESC;`,
			entry.CacheKey,
		)
		if err != nil {
			return fmt.Errorf("query cache eviction candidates: %w", err)
		}

		var candidates []cacheCandidate
		nowUnix := lastAccessed.Unix()
		for rows.Next() {
			var c cacheCandidate
			if err := rows.Scan(&c.key, &c.byteSize, &c.hitScore, &c.scoreUpdatedAt, &c.lastAccessedAt, &c.createdAt); err != nil {
				_ = rows.Close()
				return err
			}
			if c.scoreUpdatedAt == 0 {
				c.scoreUpdatedAt = c.lastAccessedAt
			}
			if c.lastAccessedAt > nowUnix {
				nowUnix = c.lastAccessedAt
			}
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		// Partition into 20% Window-LRU (most recently accessed, starting with the just-inserted entry)
		// and 80% Main pool ordered by 7-day time-decayed LFU score.
		windowBudget := maxBytes / 5
		windowBytes := entry.ByteSize
		var windowPool []cacheCandidate
		var mainPool []cacheCandidate

		for i := range candidates {
			candidates[i].decayedScore = decayedLFUScore(candidates[i].hitScore, candidates[i].scoreUpdatedAt, nowUnix)
			if windowBytes+candidates[i].byteSize <= windowBudget {
				windowBytes += candidates[i].byteSize
				windowPool = append(windowPool, candidates[i])
			} else {
				mainPool = append(mainPool, candidates[i])
			}
		}

		slices.SortFunc(mainPool, func(a, b cacheCandidate) int {
			if math.Abs(a.decayedScore-b.decayedScore) > 1e-9 {
				if a.decayedScore < b.decayedScore {
					return -1
				}
				return 1
			}
			if a.lastAccessedAt != b.lastAccessedAt {
				return cmp.Compare(a.lastAccessedAt, b.lastAccessedAt)
			}
			if a.createdAt != b.createdAt {
				return cmp.Compare(a.createdAt, b.createdAt)
			}
			return cmp.Compare(a.key, b.key)
		})

		var evictedBytes int64
		for _, c := range mainPool {
			if total <= maxBytes {
				break
			}
			evictedKeys = append(evictedKeys, c.key)
			evictedBytes += c.byteSize
			total -= c.byteSize
		}

		if total > maxBytes && len(windowPool) > 0 {
			slices.SortFunc(windowPool, func(a, b cacheCandidate) int {
				if a.lastAccessedAt != b.lastAccessedAt {
					return cmp.Compare(a.lastAccessedAt, b.lastAccessedAt)
				}
				if a.createdAt != b.createdAt {
					return cmp.Compare(a.createdAt, b.createdAt)
				}
				return cmp.Compare(a.key, b.key)
			})
			for _, c := range windowPool {
				if total <= maxBytes {
					break
				}
				evictedKeys = append(evictedKeys, c.key)
				evictedBytes += c.byteSize
				total -= c.byteSize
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
		if evictedBytes > 0 {
			if _, err := tx.ExecContext(ctx,
				`UPDATE tts_cache_meta SET total_bytes = MAX(0, total_bytes - ?) WHERE id = 1;`,
				evictedBytes,
			); err != nil {
				return fmt.Errorf("subtract evicted audio cache bytes: %w", err)
			}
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
		StyleID:             3, // ずんだもん（ノーマル）
		SpeedScale:          1.0,
		VolumePercent:       100,
		MaxChars:            90,
		AutoReadTextInVoice: true,
	}
	var st TTSGuildSettings
	var autoRead int
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice, updated_at
		 FROM tts_guild_settings
		 WHERE guild_id = ?;`,
		guildID,
	).Scan(&st.GuildID, &st.StyleID, &st.SpeedScale, &st.VolumePercent, &st.MaxChars, &autoRead, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return TTSGuildSettings{}, fmt.Errorf("get tts guild settings: %w", err)
	}
	if st.VolumePercent <= 0 {
		st.VolumePercent = 100
	}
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
	if st.VolumePercent <= 0 {
		st.VolumePercent = 100
	}
	autoRead := 0
	if st.AutoReadTextInVoice {
		autoRead = 1
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_guild_settings (guild_id, style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id) DO UPDATE SET
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   volume_percent = excluded.volume_percent,
			   max_chars = excluded.max_chars,
			   auto_read_text_in_voice = excluded.auto_read_text_in_voice,
			   updated_at = excluded.updated_at;`,
			st.GuildID, st.StyleID, st.SpeedScale, st.VolumePercent, st.MaxChars, autoRead, now.Unix(),
		)
		return err
	})
}

// UpsertTTSDictionaryEntry adds or updates a per-guild pronunciation dictionary rule.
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

// DeleteTTSDictionaryEntry deletes a dictionary rule for guildID and returns true if one existed.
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

// ListTTSDictionary returns all pronunciation rules for guildID (literals longest-first, then regex).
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

// CountTTSDictionary returns the number of dictionary entries configured for guildID.
func (s *Store) CountTTSDictionary(ctx context.Context, guildID string) (int, error) {
	var count int
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tts_dictionary WHERE guild_id = ?;`,
		guildID,
	).Scan(&count)
	return count, err
}
