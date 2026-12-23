package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func sha256HexKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestTTSCacheExistenceFilterSkipsReaderOnMiss(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Unix(1750000000, 0).UTC()

	// Seed one entry, then close the reader pool so any SQLite SELECT on miss would fail.
	hitKey := sha256HexKey("present")
	missKey := sha256HexKey("absent")
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey: hitKey, Provider: "voicevox", StyleID: 3, TextHash: hitKey,
		OpusBlob: []byte{1, 2, 3}, LastAccessedAt: now, CreatedAt: now,
	}, 1024); err != nil {
		t.Fatalf("PutAudioCache: %v", err)
	}

	if err := s.ttsCache.reader.Close(); err != nil {
		t.Fatalf("close reader: %v", err)
	}

	// Miss must short-circuit in memory without touching the closed reader pool.
	got, err := s.GetAudioCache(ctx, missKey, now)
	if err != nil || got != nil {
		t.Fatalf("expected zero-query miss (nil, nil), got entry=%+v err=%v", got, err)
	}

	// Confirm the present key actually attempts the reader pool (returns closed error).
	if _, err := s.GetAudioCache(ctx, hitKey, now); err == nil {
		t.Fatal("expected present key to query reader pool and fail after reader close")
	}
}

func TestTTSCacheMaxEntriesEvictionAndFilterSync(t *testing.T) {
	if MaxTTSCacheEntries != 65536 {
		t.Fatalf("expected MaxTTSCacheEntries=65536, got %d", MaxTTSCacheEntries)
	}

	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.maxTTSCacheEntries = 10
	t0 := time.Unix(1750000000, 0).UTC()

	keys := make([]string, 20)
	for i := range keys {
		keys[i] = sha256HexKey(fmt.Sprintf("tiny-%d", i))
		ts := t0.Add(time.Duration(i) * time.Second)
		if err := s.PutAudioCache(ctx, AudioCacheEntry{
			CacheKey: keys[i], Provider: "openjtalk", VoiceID: "mei_normal", TextHash: keys[i],
			OpusBlob: []byte{byte(i)}, LastAccessedAt: ts, CreatedAt: ts,
		}, 128*1024*1024); err != nil {
			t.Fatalf("PutAudioCache %d: %v", i, err)
		}
	}

	var dbCount int
	if err := s.TTSCacheReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tts_audio_cache;`).Scan(&dbCount); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if dbCount != 10 {
		t.Fatalf("expected 10 rows retained under entry cap 10, got %d", dbCount)
	}

	s.cacheKeysMu.RLock()
	filterEntries := s.knownCacheEntries
	filterMapLen := len(s.knownCacheKeys)
	s.cacheKeysMu.RUnlock()
	if filterEntries != 10 || filterMapLen != 10 {
		t.Fatalf("expected filter in exact sync (10, 10), got (%d, %d)", filterEntries, filterMapLen)
	}

	var surviving []string
	rows, err := s.TTSCacheReader().QueryContext(ctx, `SELECT cache_key FROM tts_audio_cache;`)
	if err != nil {
		t.Fatalf("list surviving: %v", err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatalf("scan surviving: %v", err)
		}
		surviving = append(surviving, k)
	}
	_ = rows.Close()

	// Evicted keys must no longer exist in the in-memory filter.
	survSet := make(map[string]bool, len(surviving))
	for _, k := range surviving {
		survSet[k] = true
	}
	for _, k := range keys {
		if survSet[k] {
			if !s.hasKnownCacheKey(k) {
				t.Fatalf("surviving key missing from filter: %s", k)
			}
		} else if s.hasKnownCacheKey(k) {
			t.Fatalf("evicted key leaked in filter: %s", k)
		}
	}

	// Reopen store and confirm every surviving entry is reloaded and hits.
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close(ctx)

	for _, k := range surviving {
		hit, err := s2.GetAudioCache(ctx, k, t0.Add(time.Minute))
		if err != nil || hit == nil {
			t.Fatalf("expected reloaded key %s to hit, got hit=%+v err=%v", k, hit, err)
		}
	}
}

func TestBotsDBMigrationV4ToV5AndSessionCatalogTables(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	botsPath := filepath.Join(dir, "bots.db")

	// Manually initialize bots.db at schema version 4.
	w, err := sql.Open("sqlite", buildSQLiteDSN(botsPath, true))
	if err != nil {
		t.Fatalf("open v4 writer: %v", err)
	}
	if err := applyMigrations(ctx, w, botsMigrations[:4]); err != nil {
		_ = w.Close()
		t.Fatalf("apply v1..v4: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close v4 writer: %v", err)
	}

	// Reopen through Store.Open to trigger v4 -> v5 migration.
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open (v4->v5): %v", err)
	}
	defer s.Close(ctx)

	var ver int
	if err := s.BotsReader().QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations;`).Scan(&ver); err != nil || ver != 9 {
		t.Fatalf("expected schema version 9 after v4->v9 migration, got %d err=%v", ver, err)
	}

	// Active sessions CRUD + atomic 1-time Pop.
	now := time.Unix(1750000100, 0).UTC()
	if err := s.SaveTTSActiveSessions(ctx, []TTSActiveSession{
		{GuildID: "g1", VoiceChannelID: "vc1", TextChannelID: "tc1", SavedAt: now},
		{GuildID: "g2", VoiceChannelID: "vc2", TextChannelID: "tc2", SavedAt: now},
	}); err != nil {
		t.Fatalf("SaveTTSActiveSessions: %v", err)
	}
	popped, err := s.PopTTSActiveSession(ctx, "g1")
	if err != nil || popped == nil || popped.VoiceChannelID != "vc1" || popped.TextChannelID != "tc1" {
		t.Fatalf("PopTTSActiveSession g1: got %+v err=%v", popped, err)
	}
	poppedAgain, err := s.PopTTSActiveSession(ctx, "g1")
	if err != nil || poppedAgain != nil {
		t.Fatalf("expected second PopTTSActiveSession g1 to return nil, got %+v err=%v", poppedAgain, err)
	}
	if err := s.DeleteTTSActiveSession(ctx, "g2"); err != nil {
		t.Fatalf("DeleteTTSActiveSession g2: %v", err)
	}
	rem, err := s.ListTTSActiveSessions(ctx)
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected 0 remaining active sessions, got %+v err=%v", rem, err)
	}

	// Catalog meta atomic replace.
	meta := TTSCatalogMeta{VVMTier: "commercial", BinFingerprint: "12345:1750000000", SyncedAt: now}
	if err := s.ReplaceSpeakerCatalogWithMeta(ctx, []SpeakerCatalogEntry{
		{StyleID: 3, SpeakerName: "ずんだもん", StyleName: "ノーマル", SpeakerUUID: "z"},
	}, meta); err != nil {
		t.Fatalf("ReplaceSpeakerCatalogWithMeta: %v", err)
	}
	gotMeta, err := s.GetTTSCatalogMeta(ctx)
	if err != nil || gotMeta == nil || gotMeta.VVMTier != "commercial" || gotMeta.BinFingerprint != meta.BinFingerprint {
		t.Fatalf("GetTTSCatalogMeta: got %+v err=%v", gotMeta, err)
	}
	styles, err := s.ListSpeakerCatalog(ctx)
	if err != nil || len(styles) != 1 || styles[0].StyleID != 3 {
		t.Fatalf("ListSpeakerCatalog: got %+v err=%v", styles, err)
	}
}

func TestTTSCacheTinyLFULoadsColdMainBeforeEvictingPromotedWindow(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close(ctx)

	t0 := time.Unix(1750000000, 0).UTC()
	coldMainKey := sha256HexKey("cold-main")
	coldMainKey2 := sha256HexKey("cold-main-2")
	hotWinKey1 := sha256HexKey("hot-win-1")
	hotWinKey2 := sha256HexKey("hot-win-2")
	newKey := sha256HexKey("new-insert")

	// maxBytes=100 -> windowBudget=20, mainBudget=80.
	// Seed 2 cold Main entries (30B each = 60B, score=1.0) and 2 hot Window entries (15B each = 30B, score=5.0).
	insertRaw := func(key, seg string, size int, score float64, last int64) {
		blob := make([]byte, size)
		ts := t0.Add(time.Duration(last) * time.Second).Unix()
		if _, err := s.ttsCache.writer.ExecContext(ctx,
			`INSERT INTO tts_audio_cache
			 (cache_key, provider, voice_id, style_id, speed_scale, text_hash, opus_blob, byte_size, segment, hit_score, score_updated_at, last_accessed_at, created_at)
			 VALUES (?, 'openjtalk', 'mei_normal', 3, 1.0, ?, ?, ?, ?, ?, ?, ?, ?);`,
			key, key, blob, size, seg, score, t0.Add(20*time.Second).Unix(), ts, ts,
		); err != nil {
			t.Fatalf("insert raw %s: %v", key, err)
		}
		winDelta := 0
		winCountDelta := 0
		if seg == AudioCacheSegmentWindow {
			winDelta = size
			winCountDelta = 1
		}
		if _, err := s.ttsCache.writer.ExecContext(ctx,
			`INSERT INTO tts_cache_meta (id, total_bytes, window_bytes, total_entries, window_entries)
			 VALUES (1, ?, ?, 1, ?)
			 ON CONFLICT(id) DO UPDATE SET
			   total_bytes = tts_cache_meta.total_bytes + ?,
			   window_bytes = tts_cache_meta.window_bytes + ?,
			   total_entries = tts_cache_meta.total_entries + 1,
			   window_entries = tts_cache_meta.window_entries + ?;`,
			size, winDelta, winCountDelta, size, winDelta, winCountDelta,
		); err != nil {
			t.Fatalf("update meta for %s: %v", key, err)
		}
		s.cacheKeysMu.Lock()
		s.addKnownCacheKeyLocked(key)
		s.cacheKeysMu.Unlock()
	}

	insertRaw(coldMainKey, AudioCacheSegmentMain, 30, 1.0, 1)
	insertRaw(coldMainKey2, AudioCacheSegmentMain, 30, 1.0, 2)
	insertRaw(hotWinKey1, AudioCacheSegmentWindow, 15, 5.0, 3)
	insertRaw(hotWinKey2, AudioCacheSegmentWindow, 15, 5.0, 4)

	// Trigger admission & eviction:
	// - Total = 90 + 25 = 115 > 100, Window = 30 + 25 = 55 > 20.
	// - hot-win-1 (15B, score 5.0) promotes into Main (60+15=75 <= 80).
	// - hot-win-2 (15B, score 5.0) requires loading cold Main (score 1.0) instead of comparing against promoted hot-win-1 (5.0).
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey:       newKey,
		Provider:       "openjtalk",
		VoiceID:        "mei_normal",
		StyleID:        3,
		SpeedScale:     1.0,
		TextHash:       newKey,
		OpusBlob:       make([]byte, 25),
		LastAccessedAt: t0.Add(20 * time.Second),
		CreatedAt:      t0.Add(20 * time.Second),
	}, 100); err != nil {
		t.Fatalf("PutAudioCache newKey: %v", err)
	}

	// Both hot Window entries (score 5.0) must survive, while at least one cold Main entry (score 1.0) was evicted.
	if hit, err := s.GetAudioCache(ctx, hotWinKey1, t0.Add(21*time.Second)); err != nil || hit == nil {
		t.Fatalf("expected hot-win-1 retained, got hit=%v err=%v", hit != nil, err)
	}
	if hit, err := s.GetAudioCache(ctx, hotWinKey2, t0.Add(21*time.Second)); err != nil || hit == nil {
		t.Fatalf("expected hot-win-2 admitted over cold Main, got hit=%v err=%v", hit != nil, err)
	}
	c1, _ := s.GetAudioCache(ctx, coldMainKey, t0.Add(21*time.Second))
	c2, _ := s.GetAudioCache(ctx, coldMainKey2, t0.Add(21*time.Second))
	if c1 != nil && c2 != nil {
		t.Fatal("expected cold Main entry to be evicted to admit hotter Window entry")
	}
}

func TestTTSCacheMigrationV3ToV4DropsLRUIndexTracksMetaAndHysteresis(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	cachePath := filepath.Join(dir, "tts_cache.db")

	// Seed a v3 tts_cache.db with idx_tts_audio_cache_lru and rows in both window and main.
	w, err := sql.Open("sqlite", buildSQLiteDSN(cachePath, true))
	if err != nil {
		t.Fatalf("open v3 cache writer: %v", err)
	}
	if err := applyMigrations(ctx, w, ttsCacheMigrations[:3]); err != nil {
		_ = w.Close()
		t.Fatalf("apply v1..v3: %v", err)
	}
	t0 := time.Unix(1750000000, 0).UTC().Unix()
	for i, seg := range []string{AudioCacheSegmentWindow, AudioCacheSegmentWindow, AudioCacheSegmentMain} {
		k := sha256HexKey(fmt.Sprintf("v3-seed-%d", i))
		blob := make([]byte, 10+i)
		if _, err := w.ExecContext(ctx,
			`INSERT INTO tts_audio_cache
			 (cache_key, provider, voice_id, style_id, speed_scale, text_hash, opus_blob, byte_size, segment, hit_score, score_updated_at, last_accessed_at, created_at)
			 VALUES (?, 'voicevox', '', 3, 1.0, ?, ?, ?, ?, 1.0, ?, ?, ?);`,
			k, k, blob, len(blob), seg, t0, t0+int64(i), t0,
		); err != nil {
			_ = w.Close()
			t.Fatalf("seed v3 row %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close v3 writer: %v", err)
	}

	// Reopen via Store.Open -> applies migration v4.
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open (v3->v4): %v", err)
	}
	defer s.Close(ctx)

	var ver int
	if err := s.TTSCacheReader().QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations;`).Scan(&ver); err != nil || ver != 4 {
		t.Fatalf("expected tts_cache schema version 4, got %d err=%v", ver, err)
	}
	var idxCount int
	if err := s.TTSCacheReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_tts_audio_cache_lru';`).Scan(&idxCount); err != nil || idxCount != 0 {
		t.Fatalf("expected idx_tts_audio_cache_lru dropped by v4, count=%d err=%v", idxCount, err)
	}
	var totalBytes, winBytes, totalEntries, winEntries int64
	if err := s.TTSCacheReader().QueryRowContext(ctx, `SELECT total_bytes, window_bytes, total_entries, window_entries FROM tts_cache_meta WHERE id=1;`).Scan(&totalBytes, &winBytes, &totalEntries, &winEntries); err != nil {
		t.Fatalf("read tts_cache_meta: %v", err)
	}
	if totalEntries != 3 || winEntries != 2 || totalBytes != 33 || winBytes != 21 {
		t.Fatalf("unexpected migrated meta: totalBytes=%d winBytes=%d totalEntries=%d winEntries=%d",
			totalBytes, winBytes, totalEntries, winEntries)
	}

	var journalLimit int64
	if err := s.ttsCache.writer.QueryRowContext(ctx, `PRAGMA journal_size_limit;`).Scan(&journalLimit); err != nil {
		t.Fatalf("PRAGMA journal_size_limit: %v", err)
	}
	if journalLimit != 16777216 {
		t.Fatalf("expected journal_size_limit=16777216, got %d", journalLimit)
	}

	// Verify 2% low-water eviction hysteresis when maxEntries >= 256.
	s2 := openTestStore(t)
	s2.maxTTSCacheEntries = 256
	base := time.Unix(1750001000, 0).UTC()
	for i := 0; i < 257; i++ {
		k := sha256HexKey(fmt.Sprintf("hyst-%d", i))
		ts := base.Add(time.Duration(i) * time.Second)
		if err := s2.PutAudioCache(ctx, AudioCacheEntry{
			CacheKey: k, Provider: "voicevox", StyleID: 3, TextHash: k,
			OpusBlob: []byte{1, 2, 3, 4}, LastAccessedAt: ts, CreatedAt: ts,
		}, 128*1024*1024); err != nil {
			t.Fatalf("PutAudioCache %d: %v", i, err)
		}
	}
	// 256 - 256/50 = 251 target entries after hysteresis trim.
	var actualCount, metaCount int64
	if err := s2.TTSCacheReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tts_audio_cache;`).Scan(&actualCount); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if err := s2.TTSCacheReader().QueryRowContext(ctx, `SELECT total_entries FROM tts_cache_meta WHERE id=1;`).Scan(&metaCount); err != nil {
		t.Fatalf("read meta total_entries: %v", err)
	}
	if actualCount > 251 || actualCount != metaCount {
		t.Fatalf("expected hysteresis trim to <=251 entries and exact meta sync, actual=%d meta=%d", actualCount, metaCount)
	}
}
