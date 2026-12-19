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
	if MaxTTSCacheEntries != 32768 {
		t.Fatalf("expected MaxTTSCacheEntries=32768, got %d", MaxTTSCacheEntries)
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
	if err := s.BotsReader().QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations;`).Scan(&ver); err != nil || ver != 5 {
		t.Fatalf("expected schema version 5 after v4->v5 migration, got %d err=%v", ver, err)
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
