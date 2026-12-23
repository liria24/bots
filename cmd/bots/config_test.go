package main

import (
	"log/slog"
	"testing"

	"github.com/liria24/bots/internal/vrcitems"
)

func TestLoadConfigDefaultsAndOverrides(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("DATA_DIR", "")
	t.Setenv("PUBLIC_BASE_URL", "https://discord.liria.me/")
	t.Setenv("LIRIA_OWNER_USER_IDS", "1001, 1002")
	t.Setenv("VRCITEMS_CLIENT_ID", "1129636085207683092")
	t.Setenv("VRCITEMS_MODE", "")
	t.Setenv("VRCITEMS_USE_SHARD_MANAGER", "true")
	t.Setenv("VRCITEMS_SHARDS", "2")
	t.Setenv("VRCITEMS_BLOCKED_SHOPS", "shop1, shop2")
	t.Setenv("LOG_LEVEL", "debug")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HTTPAddr != ":8080" || cfg.DataDir != "./data" {
		t.Fatalf("unexpected defaults: addr=%q dataDir=%q", cfg.HTTPAddr, cfg.DataDir)
	}
	if cfg.PublicBaseURL != "https://discord.liria.me" {
		t.Fatalf("expected trailing slash trimmed, got %q", cfg.PublicBaseURL)
	}
	if len(cfg.LiriaOwnerUserIDs) != 2 || cfg.VRCItemsClientID.String() != "1129636085207683092" {
		t.Fatalf("unexpected IDs: owners=%v clientID=%s", cfg.LiriaOwnerUserIDs, cfg.VRCItemsClientID)
	}
	if cfg.VRCItemsMode != vrcitems.ModeActive || !cfg.VRCItemsSharding || cfg.VRCItemsShards != 2 {
		t.Fatalf("unexpected vrcitems config: mode=%q sharding=%v shards=%d", cfg.VRCItemsMode, cfg.VRCItemsSharding, cfg.VRCItemsShards)
	}
	if len(cfg.BlockedShops) != 2 || cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("unexpected shops/level: shops=%v level=%v", cfg.BlockedShops, cfg.LogLevel)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	t.Setenv("VRCITEMS_MODE", "invalid")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid VRCITEMS_MODE error")
	}

	t.Setenv("VRCITEMS_MODE", "active")
	t.Setenv("VRCITEMS_SHARDS", "-1")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected negative VRCITEMS_SHARDS error")
	}

	t.Setenv("VRCITEMS_SHARDS", "0")
	t.Setenv("VRCITEMS_CLIENT_ID", "not-a-snowflake")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid VRCITEMS_CLIENT_ID error")
	}

	t.Setenv("VRCITEMS_CLIENT_ID", "")
	t.Setenv("LIRIA_OWNER_USER_IDS", "bad-id")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected invalid LIRIA_OWNER_USER_IDS error")
	}
}
