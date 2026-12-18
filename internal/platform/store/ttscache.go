package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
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

// GetAudioCache looks up a cached Opus blob by cacheKey and touches last_accessed_at on hit.
func (s *Store) GetAudioCache(ctx context.Context, cacheKey string, now time.Time) (*AudioCacheEntry, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var entry AudioCacheEntry
	var lastAccessed, createdAt int64
	err := s.ttsCache.reader.QueryRowContext(ctx,
		`SELECT cache_key, style_id, speed_scale, text_hash, opus_blob, byte_size, last_accessed_at, created_at
		 FROM tts_audio_cache
		 WHERE cache_key = ?;`,
		cacheKey,
	).Scan(
		&entry.CacheKey, &entry.StyleID, &entry.SpeedScale, &entry.TextHash,
		&entry.OpusBlob, &entry.ByteSize, &lastAccessed, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get audio cache: %w", err)
	}
	entry.LastAccessedAt = time.Unix(lastAccessed, 0).UTC()
	entry.CreatedAt = time.Unix(createdAt, 0).UTC()

	// Touch LRU timestamp on writer; non-fatal if busy/cancelled.
	_ = withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE tts_audio_cache SET last_accessed_at = ? WHERE cache_key = ?;`,
			now.Unix(), cacheKey,
		)
		return err
	})
	entry.LastAccessedAt = now

	return &entry, nil
}

// PutAudioCache stores an Opus blob and evicts oldest entries by last_accessed_at while total bytes > maxBytes.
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

	return withImmediateTx(ctx, s.ttsCache.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_audio_cache
			   (cache_key, style_id, speed_scale, text_hash, opus_blob, byte_size, last_accessed_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(cache_key) DO UPDATE SET
			   opus_blob = excluded.opus_blob,
			   byte_size = excluded.byte_size,
			   last_accessed_at = excluded.last_accessed_at;`,
			entry.CacheKey, entry.StyleID, entry.SpeedScale, entry.TextHash,
			entry.OpusBlob, entry.ByteSize, lastAccessed.Unix(), now.Unix(),
		); err != nil {
			return fmt.Errorf("insert audio cache: %w", err)
		}

		if maxBytes <= 0 {
			return nil
		}

		var total int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(byte_size), 0) FROM tts_audio_cache;`).Scan(&total); err != nil {
			return fmt.Errorf("sum audio cache size: %w", err)
		}
		if total <= maxBytes {
			return nil
		}

		rows, err := tx.QueryContext(ctx,
			`SELECT cache_key, byte_size
			 FROM tts_audio_cache
			 WHERE cache_key != ?
			 ORDER BY last_accessed_at ASC, created_at ASC;`,
			entry.CacheKey,
		)
		if err != nil {
			return fmt.Errorf("query lru candidates: %w", err)
		}
		var toDelete []string
		for rows.Next() && total > maxBytes {
			var k string
			var sz int64
			if err := rows.Scan(&k, &sz); err != nil {
				_ = rows.Close()
				return err
			}
			toDelete = append(toDelete, k)
			total -= sz
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, k := range toDelete {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tts_audio_cache WHERE cache_key = ?;`, k); err != nil {
				return fmt.Errorf("evict cache key %s: %w", k, err)
			}
		}
		return nil
	})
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
