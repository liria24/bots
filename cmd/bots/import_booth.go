package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/liria24/bots/internal/platform/store"
)

// runImportBoothKV implements `bots import-booth-kv [--data-dir /data] <path-to-json-or-kv-dir>`.
// It accepts either a single consolidated JSON file or an unstorage fs-lite directory (`data/kv`)
// and imports everything transactionally via SQLite BEGIN IMMEDIATE (never overwriting WAL DB files directly).
func runImportBoothKV(args []string) error {
	fs := flag.NewFlagSet("import-booth-kv", flag.ContinueOnError)
	dataDir := fs.String("data-dir", envOr("DATA_DIR", "./data"), "SQLite data directory containing bots.db")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: bots import-booth-kv [--data-dir=/data] <kv.json | kv-dir>")
	}
	inputPath := fs.Arg(0)

	data, err := loadBoothKVInput(inputPath)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	st, err := store.Open(ctx, *dataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close(ctx)

	stats, err := st.ImportBoothKV(ctx, data, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("import booth kv: %w", err)
	}

	fmt.Printf("Imported BOOTH KV successfully: known_ids=%d subscriptions=%d last_check=%v total_count=%v\n",
		stats.KnownIDsImported, stats.SubscriptionsImported, stats.LastCheckImported, stats.TotalCountImported)
	return nil
}

func loadBoothKVInput(inputPath string) (store.BoothKVImportData, error) {
	info, err := os.Stat(inputPath)
	if err != nil {
		return store.BoothKVImportData{}, fmt.Errorf("stat %s: %w", inputPath, err)
	}
	if info.IsDir() {
		return loadBoothKVDirectory(inputPath)
	}
	raw, err := os.ReadFile(inputPath)
	if err != nil {
		return store.BoothKVImportData{}, fmt.Errorf("read %s: %w", inputPath, err)
	}
	return parseConsolidatedKVJSON(raw)
}

func parseConsolidatedKVJSON(raw []byte) (store.BoothKVImportData, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return store.BoothKVImportData{}, fmt.Errorf("parse kv json: %w", err)
	}

	var out store.BoothKVImportData
	matched := 0
	if v, ok := firstKey(m, "booth:known_items", "booth/known_items", "known_items", "knownIds", "known_ids"); ok {
		matched++
		if err := json.Unmarshal(v, &out.KnownIDs); err != nil {
			return out, fmt.Errorf("parse known_items: %w", err)
		}
	}
	if v, ok := firstKey(m, "booth:notification_channels", "booth/notification_channels", "notification_channels", "channels"); ok {
		matched++
		if err := json.Unmarshal(v, &out.Channels); err != nil {
			return out, fmt.Errorf("parse notification_channels: %w", err)
		}
	}
	if v, ok := firstKey(m, "booth:last_check", "booth/last_check", "last_check", "lastCheck"); ok {
		matched++
		ts, err := parseFlexibleTime(v)
		if err != nil {
			return out, fmt.Errorf("parse last_check: %w", err)
		}
		out.LastCheck = ts
	}
	if v, ok := firstKey(m, "booth:total_items", "booth/total_items", "total_items", "totalCount"); ok {
		matched++
		var count int64
		if err := json.Unmarshal(v, &count); err != nil {
			return out, fmt.Errorf("parse total_items: %w", err)
		}
		out.TotalCount = &count
	}
	if matched == 0 {
		return out, errors.New("no recognized BOOTH KV keys found in JSON input")
	}
	return out, nil
}

func loadBoothKVDirectory(dir string) (store.BoothKVImportData, error) {
	var out store.BoothKVImportData
	matched := 0

	if raw, ok, err := readOptionalKVFile(dir, "known_items"); err != nil {
		return out, err
	} else if ok {
		matched++
		if err := json.Unmarshal(raw, &out.KnownIDs); err != nil {
			return out, fmt.Errorf("parse known_items file: %w", err)
		}
	}

	if raw, ok, err := readOptionalKVFile(dir, "notification_channels"); err != nil {
		return out, err
	} else if ok {
		matched++
		if err := json.Unmarshal(raw, &out.Channels); err != nil {
			return out, fmt.Errorf("parse notification_channels file: %w", err)
		}
	}

	if raw, ok, err := readOptionalKVFile(dir, "last_check"); err != nil {
		return out, err
	} else if ok {
		matched++
		ts, err := parseFlexibleTime(raw)
		if err != nil {
			return out, fmt.Errorf("parse last_check file: %w", err)
		}
		out.LastCheck = ts
	}

	if raw, ok, err := readOptionalKVFile(dir, "total_items"); err != nil {
		return out, err
	} else if ok {
		matched++
		var count int64
		if err := json.Unmarshal(raw, &count); err != nil {
			return out, fmt.Errorf("parse total_items file: %w", err)
		}
		out.TotalCount = &count
	}

	if matched == 0 {
		return out, fmt.Errorf("no recognized BOOTH KV files found in directory %s", dir)
	}
	return out, nil
}

func readOptionalKVFile(dir, key string) ([]byte, bool, error) {
	candidates := []string{
		filepath.Join(dir, "booth", key),
		filepath.Join(dir, "booth", key+".json"),
		filepath.Join(dir, "booth:"+key),
		filepath.Join(dir, "booth%3A"+key),
		filepath.Join(dir, key),
		filepath.Join(dir, key+".json"),
	}
	for _, p := range candidates {
		b, err := os.ReadFile(p)
		if err == nil {
			return b, true, nil
		}
		if !os.IsNotExist(err) {
			return nil, false, err
		}
	}
	return nil, false, nil
}

func firstKey(m map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && len(v) > 0 && strings.TrimSpace(string(v)) != "null" {
			return v, true
		}
	}
	return nil, false
}

func parseFlexibleTime(raw json.RawMessage) (*time.Time, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	// Try epoch ms / sec number first (Nitro fs-lite stored time.getTime() in ms).
	var num int64
	if err := json.Unmarshal(raw, &num); err == nil {
		if num > 1_000_000_000_000 {
			t := time.UnixMilli(num).UTC()
			return &t, nil
		}
		t := time.Unix(num, 0).UTC()
		return &t, nil
	}
	var iso string
	if err := json.Unmarshal(raw, &iso); err != nil {
		return nil, err
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return nil, err
	}
	utc := t.UTC()
	return &utc, nil
}
