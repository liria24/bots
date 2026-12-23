package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type migration struct {
	version int
	stmts   []string
}

var botsMigrations = []migration{
	{
		version: 1,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS bot_statuses (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				bot_name TEXT NOT NULL,
				message TEXT NOT NULL,
				activity_type INTEGER NOT NULL,
				set_by TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_bot_statuses_bot_created ON bot_statuses (bot_name, created_at DESC);`,

			`CREATE TABLE IF NOT EXISTS service_sync_state (
				service_id TEXT PRIMARY KEY,
				last_applied_revision INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL
			);`,

			`CREATE TABLE IF NOT EXISTS service_admins (
				service_id TEXT NOT NULL,
				discord_user_id TEXT NOT NULL,
				display_name TEXT NOT NULL DEFAULT '',
				revision INTEGER NOT NULL,
				lease_expires_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (service_id, discord_user_id)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_service_admins_user_lease ON service_admins (discord_user_id, lease_expires_at);`,

			`CREATE TABLE IF NOT EXISTS notification_routes (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				service_id TEXT NOT NULL,
				topic TEXT NOT NULL,
				guild_id TEXT NOT NULL,
				channel_id TEXT NOT NULL,
				webhook_id TEXT NOT NULL DEFAULT '',
				webhook_token TEXT NOT NULL DEFAULT '',
				created_by TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				UNIQUE (service_id, topic, guild_id, channel_id)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_notification_routes_service_topic ON notification_routes (service_id, topic);`,

			`CREATE TABLE IF NOT EXISTS vrcitems_known (
				source_id TEXT NOT NULL,
				external_id TEXT NOT NULL,
				first_seen_at INTEGER NOT NULL,
				PRIMARY KEY (source_id, external_id)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_vrcitems_known_source_seen ON vrcitems_known (source_id, first_seen_at DESC);`,

			`CREATE TABLE IF NOT EXISTS vrcitems_source_state (
				source_id TEXT PRIMARY KEY,
				last_check_at INTEGER,
				total_count INTEGER,
				consecutive_zero_count INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL
			);`,

			`CREATE TABLE IF NOT EXISTS vrcitems_subscriptions (
				guild_id TEXT PRIMARY KEY,
				channel_id TEXT NOT NULL,
				sources_json TEXT NOT NULL DEFAULT '["booth"]',
				image_mode TEXT NOT NULL DEFAULT 'safe',
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL
			);`,

			`CREATE TABLE IF NOT EXISTS vrcitems_blocklist (
				kind TEXT NOT NULL,
				source_id TEXT NOT NULL,
				target_id TEXT NOT NULL,
				reason TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL,
				PRIMARY KEY (kind, source_id, target_id)
			);`,

			`CREATE TABLE IF NOT EXISTS tts_guild_settings (
				guild_id TEXT PRIMARY KEY,
				style_id INTEGER NOT NULL DEFAULT 3,
				speed_scale REAL NOT NULL DEFAULT 1.0,
				max_chars INTEGER NOT NULL DEFAULT 90,
				auto_read_text_in_voice INTEGER NOT NULL DEFAULT 1,
				updated_at INTEGER NOT NULL
			);`,
		},
	},
	{
		version: 2,
		stmts: []string{
			`ALTER TABLE tts_guild_settings ADD COLUMN volume_percent INTEGER NOT NULL DEFAULT 100;`,
		},
	},
	{
		version: 3,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS tts_dictionary (
				guild_id TEXT NOT NULL,
				pattern TEXT NOT NULL,
				reading TEXT NOT NULL,
				is_regex INTEGER NOT NULL DEFAULT 0,
				created_by TEXT NOT NULL DEFAULT '',
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (guild_id, pattern)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_tts_dictionary_guild ON tts_dictionary (guild_id, is_regex ASC, LENGTH(pattern) DESC);`,
		},
	},
	{
		version: 4,
		stmts: []string{
			`ALTER TABLE tts_guild_settings ADD COLUMN default_provider TEXT NOT NULL DEFAULT 'openjtalk';`,
			`ALTER TABLE tts_guild_settings ADD COLUMN default_voice_id TEXT NOT NULL DEFAULT 'mei_normal';`,
			`ALTER TABLE tts_guild_settings ADD COLUMN auto_assign_openjtalk INTEGER NOT NULL DEFAULT 0;`,

			`CREATE TABLE IF NOT EXISTS tts_user_prefs (
				guild_id TEXT NOT NULL DEFAULT '',
				user_id TEXT NOT NULL,
				provider TEXT NOT NULL,
				voice_id TEXT NOT NULL DEFAULT '',
				style_id INTEGER NOT NULL DEFAULT 3,
				speed_scale REAL NOT NULL DEFAULT 1.0,
				pitch_scale REAL NOT NULL DEFAULT 0.0,
				alpha_scale REAL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (guild_id, user_id)
			);`,

			`CREATE TABLE IF NOT EXISTS tts_dict_entries (
				guild_id TEXT NOT NULL,
				entry_id INTEGER PRIMARY KEY AUTOINCREMENT,
				pattern TEXT NOT NULL,
				is_regex INTEGER NOT NULL DEFAULT 0,
				replacement TEXT NOT NULL,
				priority INTEGER NOT NULL DEFAULT 100,
				created_by TEXT NOT NULL DEFAULT '',
				updated_at INTEGER NOT NULL,
				UNIQUE (guild_id, pattern, is_regex)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_tts_dict_entries_guild_prio ON tts_dict_entries (guild_id, priority DESC, entry_id ASC);`,
			`INSERT OR IGNORE INTO tts_dict_entries (guild_id, pattern, is_regex, replacement, priority, created_by, updated_at)
			 SELECT guild_id, pattern, is_regex, reading, 100, created_by, updated_at FROM tts_dictionary;`,

			`CREATE TABLE IF NOT EXISTS tts_speaker_catalog (
				style_id INTEGER PRIMARY KEY,
				speaker_name TEXT NOT NULL,
				style_name TEXT NOT NULL,
				speaker_uuid TEXT NOT NULL DEFAULT '',
				updated_at INTEGER NOT NULL
			);`,
		},
	},
	{
		version: 5,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS tts_active_sessions (
				guild_id TEXT PRIMARY KEY,
				voice_channel_id TEXT NOT NULL,
				text_channel_id TEXT NOT NULL,
				saved_at INTEGER NOT NULL
			);`,
			`CREATE TABLE IF NOT EXISTS tts_catalog_meta (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				vvm_tier TEXT NOT NULL,
				bin_fingerprint TEXT NOT NULL,
				synced_at INTEGER NOT NULL
			);`,
		},
	},
	{
		version: 6,
		stmts: []string{
			`CREATE INDEX IF NOT EXISTS idx_tts_user_prefs_user_guild ON tts_user_prefs (user_id, guild_id);`,
		},
	},
	{
		version: 7,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS tts_telemetry_rollup (
				window_start INTEGER NOT NULL,
				window_seconds INTEGER NOT NULL,
				provider TEXT NOT NULL,
				requests INTEGER NOT NULL DEFAULT 0,
				cache_hits INTEGER NOT NULL DEFAULT 0,
				errors INTEGER NOT NULL DEFAULT 0,
				synth_ms_sum INTEGER NOT NULL DEFAULT 0,
				audio_ms_sum INTEGER NOT NULL DEFAULT 0,
				load_ms_sum INTEGER NOT NULL DEFAULT 0,
				vvm_loads INTEGER NOT NULL DEFAULT 0,
				vvm_evictions INTEGER NOT NULL DEFAULT 0,
				p50_ms INTEGER NOT NULL DEFAULT 0,
				p95_ms INTEGER NOT NULL DEFAULT 0,
				peak_active_vcs INTEGER NOT NULL DEFAULT 0,
				peak_parent_rss_mb REAL NOT NULL DEFAULT 0,
				peak_voicevox_rss_mb REAL NOT NULL DEFAULT 0,
				peak_ojt_rss_mb REAL NOT NULL DEFAULT 0,
				PRIMARY KEY (window_start, provider)
			);`,
			`CREATE INDEX IF NOT EXISTS idx_tts_telemetry_rollup_window ON tts_telemetry_rollup (window_start DESC);`,
		},
	},
	{
		version: 8,
		stmts: []string{
			`ALTER TABLE tts_guild_settings ADD COLUMN read_vc_members_only INTEGER NOT NULL DEFAULT 0;`,
			`ALTER TABLE tts_guild_settings ADD COLUMN allow_member_dict INTEGER NOT NULL DEFAULT 1;`,
		},
	},
	{
		version: 9,
		stmts: []string{
			`ALTER TABLE tts_user_prefs ADD COLUMN is_auto INTEGER NOT NULL DEFAULT 0;`,
			`CREATE INDEX IF NOT EXISTS idx_tts_user_prefs_guild_auto ON tts_user_prefs (guild_id, is_auto);`,
		},
	},
}

var ttsCacheMigrations = []migration{
	{
		version: 1,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS tts_audio_cache (
				cache_key TEXT PRIMARY KEY,
				style_id INTEGER NOT NULL,
				speed_scale REAL NOT NULL,
				text_hash TEXT NOT NULL,
				opus_blob BLOB NOT NULL,
				byte_size INTEGER NOT NULL,
				last_accessed_at INTEGER NOT NULL,
				created_at INTEGER NOT NULL
			);`,
			`CREATE INDEX IF NOT EXISTS idx_tts_audio_cache_lru ON tts_audio_cache (last_accessed_at ASC);`,
		},
	},
	{
		version: 2,
		stmts: []string{
			`ALTER TABLE tts_audio_cache ADD COLUMN hit_score REAL NOT NULL DEFAULT 1.0;`,
			`ALTER TABLE tts_audio_cache ADD COLUMN score_updated_at INTEGER NOT NULL DEFAULT 0;`,
			`CREATE TABLE IF NOT EXISTS tts_cache_meta (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				total_bytes INTEGER NOT NULL DEFAULT 0
			);`,
			`INSERT OR IGNORE INTO tts_cache_meta (id, total_bytes)
			 SELECT 1, COALESCE(SUM(byte_size), 0) FROM tts_audio_cache;`,
		},
	},
	{
		version: 3,
		stmts: []string{
			`ALTER TABLE tts_audio_cache ADD COLUMN provider TEXT NOT NULL DEFAULT 'voicevox';`,
			`ALTER TABLE tts_audio_cache ADD COLUMN voice_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE tts_audio_cache ADD COLUMN segment TEXT NOT NULL DEFAULT 'window';`,
			`CREATE INDEX IF NOT EXISTS idx_tts_audio_cache_seg_lru ON tts_audio_cache (segment, last_accessed_at ASC, created_at ASC, cache_key ASC);`,
			`CREATE INDEX IF NOT EXISTS idx_tts_audio_cache_seg_lfu ON tts_audio_cache (segment, hit_score ASC, last_accessed_at ASC, cache_key ASC);`,
			`ALTER TABLE tts_cache_meta ADD COLUMN window_bytes INTEGER NOT NULL DEFAULT 0;`,
			`UPDATE tts_cache_meta
			 SET window_bytes = COALESCE((SELECT SUM(byte_size) FROM tts_audio_cache WHERE segment = 'window'), 0)
			 WHERE id = 1;`,
		},
	},
	{
		version: 4,
		stmts: []string{
			`DROP INDEX IF EXISTS idx_tts_audio_cache_lru;`,
			`ALTER TABLE tts_cache_meta ADD COLUMN total_entries INTEGER NOT NULL DEFAULT 0;`,
			`ALTER TABLE tts_cache_meta ADD COLUMN window_entries INTEGER NOT NULL DEFAULT 0;`,
			`INSERT OR IGNORE INTO tts_cache_meta (id, total_bytes, window_bytes, total_entries, window_entries)
			 VALUES (1, 0, 0, 0, 0);`,
			`UPDATE tts_cache_meta
			 SET total_bytes = COALESCE((SELECT SUM(byte_size) FROM tts_audio_cache), 0),
			     window_bytes = COALESCE((SELECT SUM(byte_size) FROM tts_audio_cache WHERE segment = 'window'), 0),
			     total_entries = (SELECT COUNT(*) FROM tts_audio_cache),
			     window_entries = (SELECT COUNT(*) FROM tts_audio_cache WHERE segment = 'window')
			 WHERE id = 1;`,
		},
	},
}

func migrateBotsDB(ctx context.Context, writer *sql.DB) error {
	return applyMigrations(ctx, writer, botsMigrations)
}

func migrateTTSCacheDB(ctx context.Context, writer *sql.DB) error {
	return applyMigrations(ctx, writer, ttsCacheMigrations)
}

func applyMigrations(ctx context.Context, writer *sql.DB, migrations []migration) error {
	if _, err := writer.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	);`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	var current int
	if err := writer.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations;`).Scan(&current); err != nil {
		return fmt.Errorf("query current migration version: %w", err)
	}

	now := time.Now().Unix()
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if err := withImmediateTx(ctx, writer, func(tx *sql.Tx) error {
			for _, stmt := range m.stmts {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("migration v%d exec: %w", m.version, err)
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?);`, m.version, now); err != nil {
				return fmt.Errorf("record migration v%d: %w", m.version, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
