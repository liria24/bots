package store

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("Close store: %v", err)
		}
	})
	return s
}

func TestReaderEnforcesQueryOnly(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.BotsReader().ExecContext(ctx,
		`INSERT INTO bot_statuses (bot_name, message, activity_type, set_by, created_at) VALUES ('liria', 'hi', 0, '1', 1);`,
	); err == nil {
		t.Fatal("expected write on BotsReader to fail due to query_only=ON")
	}

	if _, err := s.TTSCacheReader().ExecContext(ctx,
		`INSERT INTO tts_audio_cache (cache_key, style_id, speed_scale, text_hash, opus_blob, byte_size, last_accessed_at, created_at) VALUES ('k', 3, 1.0, 'h', X'00', 1, 1, 1);`,
	); err == nil {
		t.Fatal("expected write on TTSCacheReader to fail due to query_only=ON")
	}
}

func TestConcurrentReadWriteNoBusyError(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, 64)

	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := s.SaveBotStatus(ctx, BotStatusEntry{
					BotName:      "liria",
					Message:      fmt.Sprintf("w%d-%d", worker, i),
					ActivityType: 0,
					SetBy:        "owner",
				}); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if _, err := s.ListBotStatuses(ctx, "liria", 5); err != nil {
					errs <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent store operation failed: %v", err)
	}
}

func TestMonotonicRevisionAdminSync(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	lease := now.Add(7 * 24 * time.Hour)

	res, err := s.ApplyServiceAdminSnapshot(ctx, "avatio", 5, []ServiceAdminInput{
		{DiscordUserID: "111", DisplayName: "alice"},
		{DiscordUserID: "222", DisplayName: "bob"},
	}, lease, now)
	if err != nil {
		t.Fatalf("apply rev 5: %v", err)
	}
	if !res.Applied || res.CurrentRevision != 5 || res.ActiveCount != 2 {
		t.Fatalf("unexpected rev 5 result: %+v", res)
	}

	// Out-of-order lower or equal revision must be idempotently ignored.
	for _, staleRev := range []int64{4, 5} {
		stale, err := s.ApplyServiceAdminSnapshot(ctx, "avatio", staleRev, []ServiceAdminInput{
			{DiscordUserID: "999", DisplayName: "evil"},
		}, lease, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("apply stale rev %d: %v", staleRev, err)
		}
		if stale.Applied || stale.Reason != "stale_revision" || stale.CurrentRevision != 5 {
			t.Fatalf("expected stale rev %d ignored, got %+v", staleRev, stale)
		}
	}

	// Revision 6 removes user 222.
	res6, err := s.ApplyServiceAdminSnapshot(ctx, "avatio", 6, []ServiceAdminInput{
		{DiscordUserID: "111", DisplayName: "alice"},
	}, lease, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("apply rev 6: %v", err)
	}
	if !res6.Applied || res6.CurrentRevision != 6 || res6.ActiveCount != 1 {
		t.Fatalf("unexpected rev 6 result: %+v", res6)
	}

	ok111, err := s.IsServiceAdmin(ctx, "avatio", "111", now.Add(3*time.Minute))
	if err != nil || !ok111 {
		t.Fatalf("expected 111 active, got ok=%v err=%v", ok111, err)
	}
	ok222, err := s.IsServiceAdmin(ctx, "avatio", "222", now.Add(3*time.Minute))
	if err != nil || ok222 {
		t.Fatalf("expected 222 revoked, got ok=%v err=%v", ok222, err)
	}
	// Expired lease must not grant access.
	okExpired, err := s.IsServiceAdmin(ctx, "avatio", "111", lease.Add(time.Second))
	if err != nil || okExpired {
		t.Fatalf("expected 111 expired after lease, got ok=%v err=%v", okExpired, err)
	}
}

func TestResolveNotificationRoutesFallback(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	routes := []NotificationRoute{
		{ServiceID: "*", Topic: "*", GuildID: "g1", ChannelID: "c-global"},
		{ServiceID: "avatio", Topic: "*", GuildID: "g1", ChannelID: "c-avatio-wild"},
		{ServiceID: "avatio", Topic: "feedback", GuildID: "g1", ChannelID: "c-feedback"},
	}
	for _, r := range routes {
		if _, err := s.UpsertNotificationRoute(ctx, r); err != nil {
			t.Fatalf("upsert route %+v: %v", r, err)
		}
	}

	gotExact, err := s.ResolveNotificationRoutes(ctx, "avatio", "feedback")
	if err != nil || len(gotExact) != 1 || gotExact[0].ChannelID != "c-feedback" {
		t.Fatalf("expected exact route, got %+v err=%v", gotExact, err)
	}

	gotSvcWild, err := s.ResolveNotificationRoutes(ctx, "avatio", "alert")
	if err != nil || len(gotSvcWild) != 1 || gotSvcWild[0].ChannelID != "c-avatio-wild" {
		t.Fatalf("expected service wildcard route, got %+v err=%v", gotSvcWild, err)
	}

	gotGlobalWild, err := s.ResolveNotificationRoutes(ctx, "other-svc", "alert")
	if err != nil || len(gotGlobalWild) != 1 || gotGlobalWild[0].ChannelID != "c-global" {
		t.Fatalf("expected global wildcard route, got %+v err=%v", gotGlobalWild, err)
	}
}

func TestTTSAudioCacheLRUEviction(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0).UTC()

	for i, key := range []string{"k1", "k2", "k3"} {
		if err := s.PutAudioCache(ctx, AudioCacheEntry{
			CacheKey:       key,
			StyleID:        3,
			SpeedScale:     1.0,
			TextHash:       key,
			OpusBlob:       make([]byte, 30),
			LastAccessedAt: t0.Add(time.Duration(i) * time.Second),
			CreatedAt:      t0.Add(time.Duration(i) * time.Second),
		}, 100); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	// Touch k1 so k2 becomes the oldest.
	if hit, err := s.GetAudioCache(ctx, "k1", t0.Add(10*time.Second)); err != nil || hit == nil {
		t.Fatalf("expected hit for k1, got %+v err=%v", hit, err)
	}

	// Insert k4 (30 bytes) -> total 120 > 100 -> evicts oldest (k2), keeps k1, k3, k4 (90 bytes).
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey:       "k4",
		StyleID:        3,
		SpeedScale:     1.0,
		TextHash:       "k4",
		OpusBlob:       make([]byte, 30),
		LastAccessedAt: t0.Add(20 * time.Second),
		CreatedAt:      t0.Add(20 * time.Second),
	}, 100); err != nil {
		t.Fatalf("put k4: %v", err)
	}

	if hit, err := s.GetAudioCache(ctx, "k2", t0.Add(21*time.Second)); err != nil || hit != nil {
		t.Fatalf("expected k2 evicted, got %+v err=%v", hit, err)
	}
	if hit, err := s.GetAudioCache(ctx, "k1", t0.Add(21*time.Second)); err != nil || hit == nil {
		t.Fatalf("expected k1 retained after LRU touch, got %+v err=%v", hit, err)
	}
	if hit, err := s.GetAudioCache(ctx, "k3", t0.Add(21*time.Second)); err != nil || hit == nil {
		t.Fatalf("expected k3 retained, got %+v err=%v", hit, err)
	}
	if hit, err := s.GetAudioCache(ctx, "k4", t0.Add(21*time.Second)); err != nil || hit == nil {
		t.Fatalf("expected k4 retained, got %+v err=%v", hit, err)
	}
}

func TestTTSGuildSettingsDefaultAndVolumePersistence(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	var version int
	if err := s.BotsReader().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations;`).Scan(&version); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if version != 3 {
		t.Fatalf("expected schema_migrations version 3, got %d", version)
	}

	def, err := s.GetTTSGuildSettings(ctx, "guild-new")
	if err != nil {
		t.Fatalf("GetTTSGuildSettings default: %v", err)
	}
	if def.StyleID != 3 || def.SpeedScale != 1.0 || def.VolumePercent != 100 || def.MaxChars != 90 || !def.AutoReadTextInVoice {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	def.VolumePercent = 125
	if err := s.UpsertTTSGuildSettings(ctx, def); err != nil {
		t.Fatalf("UpsertTTSGuildSettings: %v", err)
	}

	got, err := s.GetTTSGuildSettings(ctx, "guild-new")
	if err != nil {
		t.Fatalf("GetTTSGuildSettings saved: %v", err)
	}
	if got.VolumePercent != 125 {
		t.Fatalf("expected VolumePercent 125, got %d", got.VolumePercent)
	}
}

func TestBuildSQLiteDSNBusyTimeoutBeforeWAL(t *testing.T) {
	dsn := buildSQLiteDSN("/tmp/bots.db", true)
	busyIdx := strings.Index(dsn, "busy_timeout")
	walIdx := strings.Index(dsn, "journal_mode")
	if busyIdx < 0 || walIdx < 0 || busyIdx >= walIdx {
		t.Fatalf("expected busy_timeout pragma before journal_mode(WAL), got dsn=%s", dsn)
	}
}

func TestTTSAudioCacheWindowLRUAndDecayedLFU(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0).UTC()

	// Insert 5 entries of 20 bytes each with maxBytes = 100 (windowBudget = 20 bytes = 1 entry).
	for i, key := range []string{"k1", "k2", "k3", "k4", "k5"} {
		if err := s.PutAudioCache(ctx, AudioCacheEntry{
			CacheKey:       key,
			StyleID:        3,
			SpeedScale:     1.0,
			TextHash:       key,
			OpusBlob:       make([]byte, 20),
			LastAccessedAt: t0.Add(time.Duration(i) * time.Minute),
			CreatedAt:      t0.Add(time.Duration(i) * time.Minute),
		}, 100); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	// Boost k1 inside the 5-minute throttle window (3 hits at t0+10s, t0+20s, t0+30s).
	for i := 1; i <= 3; i++ {
		if hit, err := s.GetAudioCache(ctx, "k1", t0.Add(time.Duration(10*i)*time.Second)); err != nil || hit == nil {
			t.Fatalf("get k1 hit %d failed: %v", i, err)
		}
	}

	// Insert k6 (20 bytes) at t0+6m -> k2 has score 1.0 (lowest) and is outside 20% window (k6),
	// while k1's throttled hits flush inside PutAudioCache and boost its LFU score to ~4.0!
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey:       "k6",
		StyleID:        3,
		SpeedScale:     1.0,
		TextHash:       "k6",
		OpusBlob:       make([]byte, 20),
		LastAccessedAt: t0.Add(6 * time.Minute),
		CreatedAt:      t0.Add(6 * time.Minute),
	}, 100); err != nil {
		t.Fatalf("put k6: %v", err)
	}

	if hit, err := s.GetAudioCache(ctx, "k2", t0.Add(7*time.Minute)); err != nil || hit != nil {
		t.Fatalf("expected low-score k2 evicted, got %+v err=%v", hit, err)
	}
	if hit, err := s.GetAudioCache(ctx, "k1", t0.Add(7*time.Minute)); err != nil || hit == nil {
		t.Fatalf("expected high-LFU k1 retained after throttled flush, got %+v err=%v", hit, err)
	}

	// Time decay test: k1 hasn't been touched for 28 days (4 half-lives -> score decays 16x below new hits).
	tDecay := t0.Add(28 * 24 * time.Hour)
	// Refresh k3, k4, k5, k6 at tDecay so all four have fresh higher decayed score than ancient k1.
	for _, k := range []string{"k3", "k4", "k5", "k6"} {
		if hit, err := s.GetAudioCache(ctx, k, tDecay); err != nil || hit == nil {
			t.Fatalf("refresh %s at tDecay: hit=%+v err=%v", k, hit, err)
		}
	}
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey:       "k7",
		StyleID:        3,
		SpeedScale:     1.0,
		TextHash:       "k7",
		OpusBlob:       make([]byte, 20),
		LastAccessedAt: tDecay.Add(time.Minute),
		CreatedAt:      tDecay.Add(time.Minute),
	}, 100); err != nil {
		t.Fatalf("put k7: %v", err)
	}
	if hit, err := s.GetAudioCache(ctx, "k1", tDecay.Add(2*time.Minute)); err != nil || hit != nil {
		t.Fatalf("expected decayed old k1 evicted after 28 days, got %+v err=%v", hit, err)
	}
}

func TestTTSDictionaryCRUD(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if err := s.UpsertTTSDictionaryEntry(ctx, TTSDictionaryEntry{
		GuildID:   "g1",
		Pattern:   "w",
		Reading:   "わら",
		IsRegex:   false,
		CreatedBy: "u1",
	}); err != nil {
		t.Fatalf("upsert literal short: %v", err)
	}
	if err := s.UpsertTTSDictionaryEntry(ctx, TTSDictionaryEntry{
		GuildID:   "g1",
		Pattern:   "VRChat",
		Reading:   "ブイアールチャット",
		IsRegex:   false,
		CreatedBy: "u1",
	}); err != nil {
		t.Fatalf("upsert literal long: %v", err)
	}
	if err := s.UpsertTTSDictionaryEntry(ctx, TTSDictionaryEntry{
		GuildID:   "g1",
		Pattern:   `(?i)ww+`,
		Reading:   "わらわら",
		IsRegex:   true,
		CreatedBy: "u1",
	}); err != nil {
		t.Fatalf("upsert regex: %v", err)
	}

	cnt, err := s.CountTTSDictionary(ctx, "g1")
	if err != nil || cnt != 3 {
		t.Fatalf("expected count 3, got %d err=%v", cnt, err)
	}
	list, err := s.ListTTSDictionary(ctx, "g1")
	if err != nil || len(list) != 3 {
		t.Fatalf("expected 3 entries, got %+v err=%v", list, err)
	}
	// Literals ordered longest-first, then regex.
	if list[0].Pattern != "VRChat" || list[1].Pattern != "w" || !list[2].IsRegex {
		t.Fatalf("unexpected ordering: %+v", list)
	}

	deleted, err := s.DeleteTTSDictionaryEntry(ctx, "g1", "w")
	if err != nil || !deleted {
		t.Fatalf("expected deleted=true, got %v err=%v", deleted, err)
	}
}
