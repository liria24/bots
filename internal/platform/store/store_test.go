package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
		{ServiceID: "*", Topic: "alert", GuildID: "g1", ChannelID: "c-global-alert"},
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
		t.Fatalf("expected service wildcard route before (*, topic), got %+v err=%v", gotSvcWild, err)
	}

	gotTopicWild, err := s.ResolveNotificationRoutes(ctx, "other-svc", "alert")
	if err != nil || len(gotTopicWild) != 1 || gotTopicWild[0].ChannelID != "c-global-alert" {
		t.Fatalf("expected (*, topic) route before (*, *), got %+v err=%v", gotTopicWild, err)
	}

	gotGlobalWild, err := s.ResolveNotificationRoutes(ctx, "other-svc", "deploy")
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
	if version != 9 {
		t.Fatalf("expected bots.db schema_migrations version 9, got %d", version)
	}

	var cacheVersion int
	if err := s.TTSCacheReader().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations;`).Scan(&cacheVersion); err != nil {
		t.Fatalf("query tts_cache schema_migrations: %v", err)
	}
	if cacheVersion != 3 {
		t.Fatalf("expected tts_cache.db schema_migrations version 3, got %d", cacheVersion)
	}
	if got := s.BotsReader().Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("expected BotsReader MaxOpenConnections=4, got %d", got)
	}
	if got := s.TTSCacheReader().Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("expected TTSCacheReader MaxOpenConnections=4, got %d", got)
	}
	errCh := make(chan error, 8)
	for i := 0; i < 4; i++ {
		go func() {
			var v int
			errCh <- s.BotsReader().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations;`).Scan(&v)
		}()
		go func() {
			var v int
			errCh <- s.TTSCacheReader().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations;`).Scan(&v)
		}()
	}
	for i := 0; i < 8; i++ {
		if qErr := <-errCh; qErr != nil {
			t.Fatalf("concurrent reader query failed: %v", qErr)
		}
	}

	def, err := s.GetTTSGuildSettings(ctx, "guild-new")
	if err != nil {
		t.Fatalf("GetTTSGuildSettings default: %v", err)
	}
	if def.DefaultProvider != "openjtalk" || def.DefaultVoiceID != "mei_normal" || def.AutoAssignOpenJTalk ||
		def.StyleID != 3 || def.SpeedScale != 1.0 || def.VolumePercent != 100 || def.MaxChars != 90 || !def.AutoReadTextInVoice ||
		def.ReadVCMembersOnly || !def.AllowMemberDict {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	def.DefaultProvider = "voicevox"
	def.DefaultVoiceID = "takumi_happy"
	def.AutoAssignOpenJTalk = true
	def.AutoReadTextInVoice = false
	def.ReadVCMembersOnly = true
	def.AllowMemberDict = false
	def.VolumePercent = 125
	if err := s.UpsertTTSGuildSettings(ctx, def); err != nil {
		t.Fatalf("UpsertTTSGuildSettings: %v", err)
	}

	got, err := s.GetTTSGuildSettings(ctx, "guild-new")
	if err != nil {
		t.Fatalf("GetTTSGuildSettings saved: %v", err)
	}
	if got.VolumePercent != 125 || got.DefaultProvider != "voicevox" || got.DefaultVoiceID != "takumi_happy" ||
		!got.AutoAssignOpenJTalk || got.AutoReadTextInVoice || !got.ReadVCMembersOnly || got.AllowMemberDict {
		t.Fatalf("unexpected saved settings: %+v", got)
	}
}

func TestTTSUserPrefsResolutionAndReset(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	alpha := 0.52
	if err := s.UpsertTTSUserPref(ctx, TTSUserPref{
		GuildID:    "",
		UserID:     "u1",
		Provider:   "openjtalk",
		VoiceID:    "takumi_normal",
		StyleID:    3,
		SpeedScale: 1.1,
		PitchScale: -1.5,
		AlphaScale: &alpha,
	}); err != nil {
		t.Fatalf("upsert global pref: %v", err)
	}

	resolved1, err := s.ResolveTTSUserPref(ctx, "g1", "u1")
	if err != nil || resolved1 == nil || resolved1.VoiceID != "takumi_normal" || resolved1.AlphaScale == nil || *resolved1.AlphaScale != 0.52 {
		t.Fatalf("expected global fallback pref, got %+v err=%v", resolved1, err)
	}

	if err := s.UpsertTTSUserPref(ctx, TTSUserPref{
		GuildID:    "g1",
		UserID:     "u1",
		Provider:   "voicevox",
		StyleID:    8,
		SpeedScale: 1.25,
		PitchScale: 0.05,
	}); err != nil {
		t.Fatalf("upsert guild override: %v", err)
	}

	resolved2, err := s.ResolveTTSUserPref(ctx, "g1", "u1")
	if err != nil || resolved2 == nil || resolved2.GuildID != "g1" || resolved2.Provider != "voicevox" || resolved2.StyleID != 8 {
		t.Fatalf("expected guild override, got %+v err=%v", resolved2, err)
	}

	if deleted, err := s.DeleteTTSUserPref(ctx, "g1", "u1"); err != nil || !deleted {
		t.Fatalf("delete guild override failed: deleted=%v err=%v", deleted, err)
	}
	resolved3, err := s.ResolveTTSUserPref(ctx, "g1", "u1")
	if err != nil || resolved3 == nil || resolved3.GuildID != "" {
		t.Fatalf("expected fallback to global after guild delete, got %+v err=%v", resolved3, err)
	}
	if n, err := s.DeleteAllTTSUserPrefs(ctx, "g1", "u1"); err != nil || n != 1 {
		t.Fatalf("DeleteAllTTSUserPrefs got n=%d err=%v", n, err)
	}

	// Verify IsAuto flag, InsertTTSUserPrefIfAbsent race-safety, priority (manual global > auto guild), and ListGuildUserPrefs.
	inserted, err := s.InsertTTSUserPrefIfAbsent(ctx, TTSUserPref{
		GuildID: "g-auto", UserID: "u2", Provider: "openjtalk", VoiceID: "mei_happy", SpeedScale: 1.0, IsAuto: true,
	})
	if err != nil || !inserted {
		t.Fatalf("expected first InsertTTSUserPrefIfAbsent to insert, got inserted=%v err=%v", inserted, err)
	}
	inserted2, err := s.InsertTTSUserPrefIfAbsent(ctx, TTSUserPref{
		GuildID: "g-auto", UserID: "u2", Provider: "openjtalk", VoiceID: "takumi_normal", SpeedScale: 1.0, IsAuto: true,
	})
	if err != nil || inserted2 {
		t.Fatalf("expected second InsertTTSUserPrefIfAbsent ignored, got inserted=%v err=%v", inserted2, err)
	}
	resolvedAuto, err := s.ResolveTTSUserPref(ctx, "g-auto", "u2")
	if err != nil || resolvedAuto == nil || !resolvedAuto.IsAuto || resolvedAuto.VoiceID != "mei_happy" {
		t.Fatalf("expected auto guild pref retained, got %+v err=%v", resolvedAuto, err)
	}
	// Manual global pref must outrank auto-assigned guild pref.
	if err := s.UpsertTTSUserPref(ctx, TTSUserPref{
		GuildID: "", UserID: "u2", Provider: "chibi", VoiceID: "mio", SpeedScale: 1.0, IsAuto: false,
	}); err != nil {
		t.Fatalf("upsert manual global pref for u2: %v", err)
	}
	resolvedManual, err := s.ResolveTTSUserPref(ctx, "g-auto", "u2")
	if err != nil || resolvedManual == nil || resolvedManual.IsAuto || resolvedManual.GuildID != "" || resolvedManual.VoiceID != "mio" {
		t.Fatalf("expected manual global pref to beat auto guild pref, got %+v err=%v", resolvedManual, err)
	}
	guildPrefs, err := s.ListGuildUserPrefs(ctx, "g-auto")
	if err != nil || len(guildPrefs) != 1 || guildPrefs[0].UserID != "u2" || !guildPrefs[0].IsAuto {
		t.Fatalf("unexpected ListGuildUserPrefs: %+v err=%v", guildPrefs, err)
	}
}

func TestTTSDictEntriesCRUDAndOrdering(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	e1, err := s.UpsertTTSDictEntry(ctx, TTSDictEntry{
		GuildID: "g1", Pattern: "VRChat", IsRegex: false, Replacement: "ブイアールチャット", Priority: 100, CreatedBy: "u1",
	})
	if err != nil || e1.EntryID <= 0 {
		t.Fatalf("upsert e1: %+v err=%v", e1, err)
	}
	e2, err := s.UpsertTTSDictEntry(ctx, TTSDictEntry{
		GuildID: "g1", Pattern: `w{2,}`, IsRegex: true, Replacement: "わらわら", Priority: 200, CreatedBy: "u1",
	})
	if err != nil || e2.EntryID <= 0 {
		t.Fatalf("upsert e2: %+v err=%v", e2, err)
	}
	list, err := s.ListTTSDictEntries(ctx, "g1")
	if err != nil || len(list) != 2 || list[0].EntryID != e2.EntryID || list[1].EntryID != e1.EntryID {
		t.Fatalf("unexpected dict ordering: %+v err=%v", list, err)
	}
	if del, err := s.DeleteTTSDictEntry(ctx, "g2", e2.EntryID); err != nil || del {
		t.Fatalf("cross-guild delete must fail: del=%v err=%v", del, err)
	}
	if del, err := s.DeleteTTSDictEntry(ctx, "g1", e1.EntryID); err != nil || !del {
		t.Fatalf("delete e1 failed: del=%v err=%v", del, err)
	}
}

func TestSpeakerCatalogReplaceAndList(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Unix(1750000000, 0).UTC()

	err := s.ReplaceSpeakerCatalog(ctx, []SpeakerCatalogEntry{
		{StyleID: 14, SpeakerName: "冥鳴ひまり", StyleName: "ノーマル", SpeakerUUID: "uuid-himari"},
		{StyleID: 3, SpeakerName: "ずんだもん", StyleName: "ノーマル", SpeakerUUID: "uuid-zunda"},
	}, now)
	if err != nil {
		t.Fatalf("ReplaceSpeakerCatalog: %v", err)
	}
	list, err := s.ListSpeakerCatalog(ctx)
	if err != nil || len(list) != 2 || list[0].StyleID != 3 || list[1].StyleID != 14 {
		t.Fatalf("unexpected catalog list: %+v err=%v", list, err)
	}
}

func TestTTSAudioCacheNoPrematurePromotionAndMetaAccuracy(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0).UTC()

	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey: "win-1", Provider: "openjtalk", VoiceID: "mei_normal", TextHash: "w1",
		OpusBlob: make([]byte, 30), LastAccessedAt: t0, CreatedAt: t0,
	}, 200); err != nil {
		t.Fatalf("put win-1: %v", err)
	}

	// PR7-H3: Multiple hits in GetAudioCache MUST NOT unconditionally promote from Window to Main.
	for i := 1; i <= 4; i++ {
		hit, err := s.GetAudioCache(ctx, "win-1", t0.Add(time.Duration(i)*time.Second))
		if err != nil || hit == nil {
			t.Fatalf("hit %d failed: %v", i, err)
		}
		if hit.Segment != AudioCacheSegmentWindow {
			t.Fatalf("GetAudioCache must not promote Window -> Main directly, got segment=%s", hit.Segment)
		}
	}

	var totalBytes, windowBytes int64
	if err := s.TTSCacheReader().QueryRowContext(ctx, `SELECT total_bytes, window_bytes FROM tts_cache_meta WHERE id = 1;`).Scan(&totalBytes, &windowBytes); err != nil {
		t.Fatalf("query meta: %v", err)
	}
	if totalBytes != 30 || windowBytes != 30 {
		t.Fatalf("expected meta total=30 window=30, got total=%d window=%d", totalBytes, windowBytes)
	}
}

func TestSubscriptionEmptySourcesDoesNotHardcodeBooth(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.UpsertSubscription(ctx, Subscription{
		GuildID:   "g-all",
		ChannelID: "123",
		Sources:   nil,
		ImageMode: "safe",
	}); err != nil {
		t.Fatalf("UpsertSubscription: %v", err)
	}
	got, err := s.GetSubscription(ctx, "g-all")
	if err != nil || got == nil {
		t.Fatalf("GetSubscription: %+v err=%v", got, err)
	}
	if len(got.Sources) != 0 {
		t.Fatalf("L-2: expected empty Sources (subscribe all), got %+v", got.Sources)
	}
}

func TestTTSAudioCacheWindowLRUBurstProtectsMainLFU(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0).UTC()

	// Total capacity = 100 bytes (Window = 20 bytes, Main = 80 bytes).
	// Seed greeting (20 bytes) and hit it 3 times so TinyLFU promotes it to Main on overflow.
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey: "greeting", Provider: "openjtalk", VoiceID: "mei_normal", TextHash: "greeting",
		OpusBlob: make([]byte, 20), LastAccessedAt: t0, CreatedAt: t0,
	}, 100); err != nil {
		t.Fatalf("put greeting: %v", err)
	}
	for i := 1; i <= 3; i++ {
		if hit, err := s.GetAudioCache(ctx, "greeting", t0.Add(time.Duration(i)*time.Second)); err != nil || hit == nil {
			t.Fatalf("hit greeting %d failed: %v", i, err)
		}
	}

	// Simulate burst of 10 unique 20-byte one-shot chat messages in Window.
	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("burst-%d", i)
		ts := t0.Add(time.Duration(10+i) * time.Second)
		if err := s.PutAudioCache(ctx, AudioCacheEntry{
			CacheKey: key, Provider: "openjtalk", VoiceID: "mei_normal", TextHash: key,
			OpusBlob: make([]byte, 20), LastAccessedAt: ts, CreatedAt: ts,
		}, 100); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	hit, err := s.GetAudioCache(ctx, "greeting", t0.Add(30*time.Second))
	if err != nil || hit == nil || hit.Segment != AudioCacheSegmentMain {
		t.Fatalf("expected greeting promoted and preserved in Main after burst, got %+v err=%v", hit, err)
	}
	if evicted, err := s.GetAudioCache(ctx, "burst-0", t0.Add(30*time.Second)); err != nil || evicted != nil {
		t.Fatalf("expected burst-0 evicted, got %+v err=%v", evicted, err)
	}

	// Verify tts_cache_meta stays consistent with actual SUM(byte_size).
	var metaTotal, metaWindow, actualTotal, actualWindow int64
	_ = s.TTSCacheReader().QueryRowContext(ctx, `SELECT total_bytes, window_bytes FROM tts_cache_meta WHERE id = 1;`).Scan(&metaTotal, &metaWindow)
	_ = s.TTSCacheReader().QueryRowContext(ctx, `SELECT COALESCE(SUM(byte_size), 0) FROM tts_audio_cache;`).Scan(&actualTotal)
	_ = s.TTSCacheReader().QueryRowContext(ctx, `SELECT COALESCE(SUM(byte_size), 0) FROM tts_audio_cache WHERE segment = 'window';`).Scan(&actualWindow)
	if metaTotal != actualTotal || metaWindow != actualWindow {
		t.Fatalf("meta drift: meta=(%d,%d) actual=(%d,%d)", metaTotal, metaWindow, actualTotal, actualWindow)
	}
}

func TestTTSAudioCacheTimeDecayingLFU(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0).UTC()

	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey: "old-hot", Provider: "voicevox", StyleID: 3, TextHash: "old-hot",
		OpusBlob: make([]byte, 40), Segment: AudioCacheSegmentMain, HitScore: 4.0,
		ScoreUpdatedAt: t0, LastAccessedAt: t0, CreatedAt: t0,
	}, 100); err != nil {
		t.Fatalf("put old-hot: %v", err)
	}

	tLater := t0.Add(10 * 24 * time.Hour)
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey: "fresh-warm", Provider: "voicevox", StyleID: 3, TextHash: "fresh-warm",
		OpusBlob: make([]byte, 40), Segment: AudioCacheSegmentMain, HitScore: 2.5,
		ScoreUpdatedAt: tLater, LastAccessedAt: tLater, CreatedAt: tLater,
	}, 100); err != nil {
		t.Fatalf("put fresh-warm: %v", err)
	}

	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey: "new-window", Provider: "voicevox", StyleID: 3, TextHash: "new-window",
		OpusBlob: make([]byte, 40), LastAccessedAt: tLater.Add(time.Second), CreatedAt: tLater.Add(time.Second),
	}, 100); err != nil {
		t.Fatalf("put new-window: %v", err)
	}

	if oldHit, err := s.GetAudioCache(ctx, "old-hot", tLater.Add(2*time.Second)); err != nil || oldHit != nil {
		t.Fatalf("expected decayed old-hot evicted, got %+v err=%v", oldHit, err)
	}
	if freshHit, err := s.GetAudioCache(ctx, "fresh-warm", tLater.Add(2*time.Second)); err != nil || freshHit == nil {
		t.Fatalf("expected fresh-warm retained, got %+v err=%v", freshHit, err)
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

func TestStoreRestrictivePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are verified on Linux/Unix")
	}
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close(context.Background()) }()

	di, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dataDir: %v", err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected dataDir mode 0700, got %#o", perm)
	}
	for _, name := range []string{"bots.db", "tts_cache.db"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected %s mode 0600, got %#o", name, perm)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if sfi, err := os.Stat(filepath.Join(dir, name+suffix)); err == nil {
				if perm := sfi.Mode().Perm(); perm != 0o600 {
					t.Fatalf("expected %s%s mode 0600, got %#o", name, suffix, perm)
				}
			}
		}
	}
}

func TestSubscriptionCorruptSourcesFailClosed(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.BotsWriter().ExecContext(ctx,
		`INSERT INTO vrcitems_subscriptions (guild_id, channel_id, sources_json, image_mode, created_at, updated_at)
		 VALUES ('g-bad', '111', '{corrupt', 'safe', 1, 1);`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSubscription(ctx, Subscription{
		GuildID: "g-all", ChannelID: "222", Sources: []string{}, ImageMode: "safe",
	}); err != nil {
		t.Fatal(err)
	}

	bad, err := s.GetSubscription(ctx, "g-bad")
	if err != nil || bad == nil {
		t.Fatalf("GetSubscription g-bad: %+v err=%v", bad, err)
	}
	if !bad.SourcesCorrupt || bad.Sources == nil || len(bad.Sources) != 0 {
		t.Fatalf("expected corrupt subscription flagged with non-nil empty Sources, got %+v", bad)
	}

	all, err := s.GetSubscription(ctx, "g-all")
	if err != nil || all == nil {
		t.Fatalf("GetSubscription g-all: %+v err=%v", all, err)
	}
	if all.SourcesCorrupt || len(all.Sources) != 0 {
		t.Fatalf("expected valid [] subscription not corrupt, got %+v", all)
	}

	subs, err := s.ListSubscriptions(ctx)
	if err != nil || len(subs) != 2 {
		t.Fatalf("ListSubscriptions: %+v err=%v", subs, err)
	}
	for _, sub := range subs {
		if sub.GuildID == "g-bad" && (!sub.SourcesCorrupt || sub.Sources == nil || len(sub.Sources) != 0) {
			t.Fatalf("ListSubscriptions bad mismatch: %+v", sub)
		}
		if sub.GuildID == "g-all" && sub.SourcesCorrupt {
			t.Fatalf("ListSubscriptions valid mismatch: %+v", sub)
		}
	}
}

func TestLayer5SQLiteIndexPragmasResolveAndAsyncTouchPower(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// 1. Migration v6 index exists.
	var idxName string
	if err := s.BotsReader().QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_tts_user_prefs_user_guild';`,
	).Scan(&idxName); err != nil || idxName != "idx_tts_user_prefs_user_guild" {
		t.Fatalf("expected idx_tts_user_prefs_user_guild index, got %q err=%v", idxName, err)
	}

	// 2. buildSQLiteDSNWithCache includes temp_store(MEMORY) and cache_size.
	dsn := buildSQLiteDSNWithCache("/tmp/tts_cache.db", false, -8000)
	if !strings.Contains(dsn, "temp_store%28MEMORY%29") && !strings.Contains(dsn, "temp_store(MEMORY)") {
		t.Fatalf("expected temp_store(MEMORY) pragma in dsn=%s", dsn)
	}
	if !strings.Contains(dsn, "cache_size%28-8000%29") && !strings.Contains(dsn, "cache_size(-8000)") {
		t.Fatalf("expected cache_size(-8000) pragma in dsn=%s", dsn)
	}

	// 3. Single-query ResolveTTSUserPref prefers guild override over global.
	if err := s.UpsertTTSUserPref(ctx, TTSUserPref{GuildID: "", UserID: "u1", Provider: "openjtalk", VoiceID: "global", SpeedScale: 1.0}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ResolveTTSUserPref(ctx, "g1", "u1")
	if err != nil || got == nil || got.GuildID != "" || got.VoiceID != "global" {
		t.Fatalf("expected global pref, got %+v err=%v", got, err)
	}
	if err := s.UpsertTTSUserPref(ctx, TTSUserPref{GuildID: "g1", UserID: "u1", Provider: "voicevox", StyleID: 7, SpeedScale: 1.2}); err != nil {
		t.Fatal(err)
	}
	got, err = s.ResolveTTSUserPref(ctx, "g1", "u1")
	if err != nil || got == nil || got.GuildID != "g1" || got.StyleID != 7 {
		t.Fatalf("expected guild override pref, got %+v err=%v", got, err)
	}

	// 4. SQLite POWER() decay accuracy in flushCacheTouchesTx & lastTouchSync pruning.
	t0 := time.Unix(1750000000, 0).UTC()
	if err := s.PutAudioCache(ctx, AudioCacheEntry{
		CacheKey:       "decay-key",
		StyleID:        1,
		SpeedScale:     1.0,
		TextHash:       "h",
		OpusBlob:       []byte{1, 2, 3, 4},
		LastAccessedAt: t0,
		CreatedAt:      t0,
		ScoreUpdatedAt: t0,
	}, 1024); err != nil {
		t.Fatal(err)
	}
	// Seed an ancient lastTouchSync entry to verify pruning.
	oldPrefix := cacheKeyPrefix("stale-sync-key")
	s.touchMu.Lock()
	s.lastTouchSync[oldPrefix] = t0.Add(-time.Hour)
	s.touchMu.Unlock()

	t24h := t0.Add(24 * time.Hour)
	if hit, err := s.GetAudioCache(ctx, "decay-key", t24h); err != nil || hit == nil {
		t.Fatalf("GetAudioCache decay-key: %+v err=%v", hit, err)
	}
	if err := s.flushPendingCacheTouches(ctx); err != nil {
		t.Fatalf("flushPendingCacheTouches: %v", err)
	}

	var score float64
	if err := s.TTSCacheReader().QueryRowContext(ctx,
		`SELECT hit_score FROM tts_audio_cache WHERE cache_key = 'decay-key';`,
	).Scan(&score); err != nil {
		t.Fatal(err)
	}
	// Initial hit_score = 1.0; after 24h (1 half-life) decay = 0.5; + 1 hit = 1.5.
	if score < 1.49 || score > 1.51 {
		t.Fatalf("expected decayed hit_score ~1.5 from SQLite POWER(), got %f", score)
	}

	s.touchMu.Lock()
	_, staleStillPresent := s.lastTouchSync[oldPrefix]
	s.touchMu.Unlock()
	if staleStillPresent {
		t.Fatal("expected stale lastTouchSync entry pruned after flush")
	}
}

func TestSQLitePageCacheAndReaderPoolLimits(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	pools := []struct {
		name    string
		wantMax int
		db      interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
			Stats() sql.DBStats
		}
	}{
		{"bots writer", 1, s.BotsWriter()},
		{"bots reader", 4, s.BotsReader()},
		{"tts_cache writer", 1, s.TTSCacheWriter()},
		{"tts_cache reader", 4, s.TTSCacheReader()},
	}
	for _, p := range pools {
		var cacheSize int
		if err := p.db.QueryRowContext(ctx, `PRAGMA cache_size;`).Scan(&cacheSize); err != nil {
			t.Fatalf("%s PRAGMA cache_size: %v", p.name, err)
		}
		if cacheSize != -1000 {
			t.Fatalf("%s cache_size = %d, want -1000", p.name, cacheSize)
		}
		if got := p.db.Stats().MaxOpenConnections; got != p.wantMax {
			t.Fatalf("%s MaxOpenConnections = %d, want %d", p.name, got, p.wantMax)
		}
	}
}

func TestTTSTelemetryRollupUpsertQueryAndPrune(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Unix(1750003200, 0).UTC()
	old := now.Add(-100 * 24 * time.Hour)

	if err := s.InsertTTSTelemetryRollup(ctx, []TTSTelemetryRollupRow{
		{
			WindowStart:       old.Unix(),
			WindowSeconds:     3600,
			Provider:          "openjtalk",
			Requests:          5,
			PeakActiveVCs:     1,
			PeakParentRSSMB:   50.5,
			PeakVoicevoxRSSMB: 0,
		},
		{
			WindowStart:       now.Unix(),
			WindowSeconds:     1800,
			Provider:          "voicevox",
			Requests:          10,
			CacheHits:         4,
			Errors:            1,
			SynthMsSum:        1200,
			AudioMsSum:        2400,
			LoadMsSum:         300,
			VVMLoads:          1,
			VVMEvictions:      2,
			P50Ms:             150,
			P95Ms:             400,
			PeakActiveVCs:     2,
			PeakParentRSSMB:   64.0,
			PeakVoicevoxRSSMB: 310.0,
		},
	}); err != nil {
		t.Fatalf("InsertTTSTelemetryRollup initial: %v", err)
	}

	// Second flush in same window accumulates counters and takes max peaks/percentiles.
	if err := s.InsertTTSTelemetryRollup(ctx, []TTSTelemetryRollupRow{
		{
			WindowStart:       now.Unix(),
			WindowSeconds:     3600,
			Provider:          "voicevox",
			Requests:          6,
			CacheHits:         2,
			SynthMsSum:        800,
			AudioMsSum:        1600,
			VVMEvictions:      1,
			P50Ms:             120,
			P95Ms:             600,
			PeakActiveVCs:     3,
			PeakParentRSSMB:   72.5,
			PeakVoicevoxRSSMB: 280.0,
		},
	}); err != nil {
		t.Fatalf("InsertTTSTelemetryRollup upsert: %v", err)
	}

	rows, err := s.QueryTTSTelemetryRollup(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("QueryTTSTelemetryRollup: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 recent row, got %+v", rows)
	}
	r := rows[0]
	if r.Requests != 16 || r.CacheHits != 6 || r.Errors != 1 || r.VVMEvictions != 3 ||
		r.WindowSeconds != 3600 || r.P50Ms != 150 || r.P95Ms != 600 ||
		r.PeakActiveVCs != 3 || r.PeakParentRSSMB != 72.5 || r.PeakVoicevoxRSSMB != 310.0 {
		t.Fatalf("unexpected accumulated row: %+v", r)
	}

	deleted, err := s.PruneTTSTelemetryRollup(ctx, now.Add(-90*24*time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("PruneTTSTelemetryRollup = (%d, %v), want (1, nil)", deleted, err)
	}
}
