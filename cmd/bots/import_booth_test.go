package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/liria24/bots/internal/platform/store"
)

func openVerifyStore(ctx context.Context, dataDir string) (*store.Store, error) {
	return store.Open(ctx, dataDir)
}

func TestImportBoothKVConsolidatedJSONAndDirectory(t *testing.T) {
	ctx := context.Background()

	// 1. Consolidated JSON file (used by railway volume files upload -> /data/import/kv.json).
	dataDir1 := t.TempDir()
	kvFile := filepath.Join(t.TempDir(), "kv.json")
	jsonBody := `{
		"booth:known_items": ["600001", "600002"],
		"booth:notification_channels": {"111": "222", "333": "444"},
		"booth:last_check": 1750000000000,
		"booth:total_items": 98765
	}`
	if err := os.WriteFile(kvFile, []byte(jsonBody), 0o600); err != nil {
		t.Fatalf("write kv json: %v", err)
	}
	if err := runImportBoothKV([]string{"--data-dir", dataDir1, kvFile}); err != nil {
		t.Fatalf("runImportBoothKV json: %v", err)
	}

	// Verify imported data via store.Open.
	st1, err := openVerifyStore(ctx, dataDir1)
	if err != nil {
		t.Fatalf("openVerifyStore: %v", err)
	}
	defer st1.Close(ctx)

	ids, err := st1.LoadRecentKnownIDs(ctx, "booth", 100)
	if err != nil || len(ids) != 2 {
		t.Fatalf("expected 2 known ids, got %+v err=%v", ids, err)
	}
	sub, err := st1.GetSubscription(ctx, "111")
	if err != nil || sub == nil || sub.ChannelID != "222" {
		t.Fatalf("expected guild 111 -> channel 222, got %+v err=%v", sub, err)
	}
	state, err := st1.GetSourceState(ctx, "booth")
	if err != nil || state == nil || state.TotalCount == nil || *state.TotalCount != 98765 {
		t.Fatalf("expected totalCount 98765, got %+v err=%v", state, err)
	}

	// 2. Unstorage fs-lite directory layout (data/kv/booth/...).
	dataDir2 := t.TempDir()
	kvDir := t.TempDir()
	boothDir := filepath.Join(kvDir, "booth")
	if err := os.MkdirAll(boothDir, 0o755); err != nil {
		t.Fatalf("mkdir boothDir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(boothDir, "known_items"), []byte(`["700001"]`), 0o600)
	_ = os.WriteFile(filepath.Join(boothDir, "notification_channels"), []byte(`{"555":"666"}`), 0o600)
	_ = os.WriteFile(filepath.Join(boothDir, "last_check"), []byte(`"2026-12-18T10:00:00Z"`), 0o600)
	_ = os.WriteFile(filepath.Join(boothDir, "total_items"), []byte(`42`), 0o600)

	if err := runImportBoothKV([]string{"--data-dir", dataDir2, kvDir}); err != nil {
		t.Fatalf("runImportBoothKV dir: %v", err)
	}
	st2, err := openVerifyStore(ctx, dataDir2)
	if err != nil {
		t.Fatalf("openVerifyStore 2: %v", err)
	}
	defer st2.Close(ctx)
	sub2, err := st2.GetSubscription(ctx, "555")
	if err != nil || sub2 == nil || sub2.ChannelID != "666" {
		t.Fatalf("expected guild 555 -> channel 666, got %+v err=%v", sub2, err)
	}

	// 3. Input with zero recognized keys must return an error (exit 1).
	emptyJSON := filepath.Join(t.TempDir(), "empty.json")
	_ = os.WriteFile(emptyJSON, []byte(`{"unrelated":"value"}`), 0o600)
	if err := runImportBoothKV([]string{"--data-dir", t.TempDir(), emptyJSON}); err == nil {
		t.Fatal("expected error when JSON has 0 matching BOOTH KV keys")
	}
	if err := runImportBoothKV([]string{"--data-dir", t.TempDir(), t.TempDir()}); err == nil {
		t.Fatal("expected error when directory has 0 matching BOOTH KV files")
	}
}
