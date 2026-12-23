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
}

func TestConcurrentReadWriteNoBusyError(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, 64)

	for w := range 4 {
		wg.Go(func() {
			for i := range 20 {
				if _, err := s.SaveBotStatus(ctx, BotStatusEntry{
					BotName:      "liria",
					Message:      fmt.Sprintf("w%d-%d", w, i),
					ActivityType: 0,
					SetBy:        "owner",
				}); err != nil {
					errs <- err
					return
				}
			}
		})
	}

	for range 6 {
		wg.Go(func() {
			for range 30 {
				if _, err := s.ListBotStatuses(ctx, "liria", 5); err != nil {
					errs <- err
					return
				}
			}
		})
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
		t.Fatalf("expected empty Sources (subscribe all), got %+v", got.Sources)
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

func TestBuildSQLiteDSNBusyTimeoutBeforeWAL(t *testing.T) {
	dsn := buildSQLiteDSN("/tmp/bots.db", true)
	busyIdx := strings.Index(dsn, "busy_timeout")
	walIdx := strings.Index(dsn, "journal_mode")
	if busyIdx < 0 || walIdx < 0 || busyIdx >= walIdx {
		t.Fatalf("expected busy_timeout pragma before journal_mode(WAL), got dsn=%s", dsn)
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
	fi, err := os.Stat(filepath.Join(dir, "bots.db"))
	if err != nil {
		t.Fatalf("stat bots.db: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected bots.db mode 0600, got %#o", perm)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if sfi, err := os.Stat(filepath.Join(dir, "bots.db"+suffix)); err == nil {
			if perm := sfi.Mode().Perm(); perm != 0o600 {
				t.Fatalf("expected bots.db%s mode 0600, got %#o", suffix, perm)
			}
		}
	}
}

func TestSQLitePageCacheAndReaderPoolLimits(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	var version int
	if err := s.BotsReader().QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations;`).Scan(&version); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if version != 1 {
		t.Fatalf("expected bots.db schema_migrations version 1, got %d", version)
	}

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
