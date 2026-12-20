package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// SourceState stores polling state for a catalog ItemSource.
type SourceState struct {
	SourceID             string
	LastCheckAt          *time.Time
	TotalCount           *int64
	ConsecutiveZeroCount int
	UpdatedAt            time.Time
}

// Subscription represents a guild's vrc-items delivery subscription.
type Subscription struct {
	GuildID        string
	ChannelID      string
	Sources        []string
	SourcesCorrupt bool
	ImageMode      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// BlocklistEntry excludes a shop or item from vrc-items notifications.
type BlocklistEntry struct {
	Kind      string // "shop" or "item"
	SourceID  string
	TargetID  string
	Reason    string
	CreatedAt time.Time
}

// BoothKVImportData is the parsed payload from legacy vrc-item-bot-booth KV files.
type BoothKVImportData struct {
	KnownIDs   []string
	Channels   map[string]string // guildID -> channelID
	LastCheck  *time.Time
	TotalCount *int64
}

// BoothKVImportStats summarizes what was imported into bots.db.
type BoothKVImportStats struct {
	KnownIDsImported      int
	SubscriptionsImported int
	LastCheckImported     bool
	TotalCountImported    bool
}

// LoadRecentKnownIDs returns up to limit recent external IDs for sourceID ordered oldest-to-newest
// so callers can populate an in-memory ring preserving recency order.
func (s *Store) LoadRecentKnownIDs(ctx context.Context, sourceID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 10000
	}
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT external_id FROM (
			SELECT external_id, first_seen_at, rowid
			FROM vrcitems_known
			WHERE source_id = ?
			ORDER BY first_seen_at DESC, rowid DESC
			LIMIT ?
		) ORDER BY first_seen_at ASC, rowid ASC;`,
		sourceID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("load recent known ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan known id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// MarkKnownItems inserts newly seen external IDs for sourceID atomically.
func (s *Store) MarkKnownItems(ctx context.Context, sourceID string, externalIDs []string, now time.Time) error {
	if len(externalIDs) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT OR IGNORE INTO vrcitems_known (source_id, external_id, first_seen_at) VALUES (?, ?, ?);`,
		)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, id := range externalIDs {
			if id == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, sourceID, id, ts); err != nil {
				return err
			}
		}
		return nil
	})
}

// CountKnownItems returns total stored known items for sourceID.
func (s *Store) CountKnownItems(ctx context.Context, sourceID string) (int64, error) {
	var count int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM vrcitems_known WHERE source_id = ?;`,
		sourceID,
	).Scan(&count)
	return count, err
}

// GetSourceState loads polling metadata for sourceID, returning nil if never recorded.
func (s *Store) GetSourceState(ctx context.Context, sourceID string) (*SourceState, error) {
	var st SourceState
	var lastCheck sql.NullInt64
	var totalCount sql.NullInt64
	var updatedAt int64

	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT source_id, last_check_at, total_count, consecutive_zero_count, updated_at
		 FROM vrcitems_source_state
		 WHERE source_id = ?;`,
		sourceID,
	).Scan(&st.SourceID, &lastCheck, &totalCount, &st.ConsecutiveZeroCount, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get source state: %w", err)
	}
	if lastCheck.Valid {
		t := time.Unix(lastCheck.Int64, 0).UTC()
		st.LastCheckAt = &t
	}
	if totalCount.Valid {
		v := totalCount.Int64
		st.TotalCount = &v
	}
	st.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return &st, nil
}

// UpdateSourceState upserts polling metadata for sourceID.
func (s *Store) UpdateSourceState(ctx context.Context, st SourceState) error {
	now := st.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var lastCheck sql.NullInt64
	if st.LastCheckAt != nil {
		lastCheck = sql.NullInt64{Int64: st.LastCheckAt.Unix(), Valid: true}
	}
	var totalCount sql.NullInt64
	if st.TotalCount != nil {
		totalCount = sql.NullInt64{Int64: *st.TotalCount, Valid: true}
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO vrcitems_source_state (source_id, last_check_at, total_count, consecutive_zero_count, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(source_id) DO UPDATE SET
			   last_check_at = COALESCE(excluded.last_check_at, vrcitems_source_state.last_check_at),
			   total_count = COALESCE(excluded.total_count, vrcitems_source_state.total_count),
			   consecutive_zero_count = excluded.consecutive_zero_count,
			   updated_at = excluded.updated_at;`,
			st.SourceID, lastCheck, totalCount, st.ConsecutiveZeroCount, now.Unix(),
		)
		return err
	})
}

// UpsertSubscription inserts or updates a guild's subscription.
func (s *Store) UpsertSubscription(ctx context.Context, sub Subscription) (Subscription, error) {
	now := time.Now().UTC()
	if sub.CreatedAt.IsZero() {
		sub.CreatedAt = now
	}
	sub.UpdatedAt = now
	if sub.Sources == nil {
		sub.Sources = []string{}
	}
	if sub.ImageMode == "" {
		sub.ImageMode = "safe"
	}
	sourcesBytes, err := json.Marshal(sub.Sources)
	if err != nil {
		return Subscription{}, fmt.Errorf("marshal sources: %w", err)
	}

	err = withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO vrcitems_subscriptions (guild_id, channel_id, sources_json, image_mode, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id) DO UPDATE SET
			   channel_id = excluded.channel_id,
			   sources_json = excluded.sources_json,
			   image_mode = excluded.image_mode,
			   updated_at = excluded.updated_at;`,
			sub.GuildID, sub.ChannelID, string(sourcesBytes), sub.ImageMode, sub.CreatedAt.Unix(), sub.UpdatedAt.Unix(),
		)
		return err
	})
	if err != nil {
		return Subscription{}, fmt.Errorf("upsert subscription: %w", err)
	}
	return sub, nil
}

// GetSubscription loads a guild's subscription, returning nil if not found.
func (s *Store) GetSubscription(ctx context.Context, guildID string) (*Subscription, error) {
	var sub Subscription
	var sourcesRaw string
	var createdAt, updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, channel_id, sources_json, image_mode, created_at, updated_at
		 FROM vrcitems_subscriptions
		 WHERE guild_id = ?;`,
		guildID,
	).Scan(&sub.GuildID, &sub.ChannelID, &sourcesRaw, &sub.ImageMode, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get subscription: %w", err)
	}
	if err := json.Unmarshal([]byte(sourcesRaw), &sub.Sources); err != nil {
		slog.Error("corrupt sources_json in vrcitems_subscriptions; failing closed",
			slog.String("guild_id", sub.GuildID),
			slog.Any("err", err),
		)
		sub.Sources = []string{}
		sub.SourcesCorrupt = true
	}
	sub.CreatedAt = time.Unix(createdAt, 0).UTC()
	sub.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return &sub, nil
}

// SetSubscriptionImageMode updates only image_mode for an existing guild subscription.
func (s *Store) SetSubscriptionImageMode(ctx context.Context, guildID, mode string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var updated bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE vrcitems_subscriptions SET image_mode = ?, updated_at = ? WHERE guild_id = ?;`,
			mode, now.Unix(), guildID,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		updated = n > 0
		return nil
	})
	return updated, err
}

// DeleteSubscriptionByGuild removes the subscription for guildID (e.g. GUILD_DELETE or unregister).
func (s *Store) DeleteSubscriptionByGuild(ctx context.Context, guildID string) (bool, error) {
	var deleted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM vrcitems_subscriptions WHERE guild_id = ?;`, guildID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		deleted = n > 0
		return nil
	})
	return deleted, err
}

// DeleteSubscriptionByChannel purges all subscriptions targeting channelID (e.g. on Discord 404 / 10003).
func (s *Store) DeleteSubscriptionByChannel(ctx context.Context, channelID string) (int64, error) {
	var deleted int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM vrcitems_subscriptions WHERE channel_id = ?;`, channelID)
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		return err
	})
	return deleted, err
}

// ListSubscriptions lists all guild subscriptions.
func (s *Store) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, channel_id, sources_json, image_mode, created_at, updated_at
		 FROM vrcitems_subscriptions
		 ORDER BY created_at ASC, guild_id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions: %w", err)
	}
	defer rows.Close()

	var subs []Subscription
	for rows.Next() {
		var sub Subscription
		var sourcesRaw string
		var createdAt, updatedAt int64
		if err := rows.Scan(&sub.GuildID, &sub.ChannelID, &sourcesRaw, &sub.ImageMode, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan subscription: %w", err)
		}
		if err := json.Unmarshal([]byte(sourcesRaw), &sub.Sources); err != nil {
			slog.Error("corrupt sources_json in vrcitems_subscriptions; failing closed",
				slog.String("guild_id", sub.GuildID),
				slog.Any("err", err),
			)
			sub.Sources = []string{}
			sub.SourcesCorrupt = true
		}
		sub.CreatedAt = time.Unix(createdAt, 0).UTC()
		sub.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// AddBlocklistEntry inserts or updates a shop/item exclusion rule.
func (s *Store) AddBlocklistEntry(ctx context.Context, entry BlocklistEntry) error {
	now := entry.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO vrcitems_blocklist (kind, source_id, target_id, reason, created_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(kind, source_id, target_id) DO UPDATE SET
			   reason = excluded.reason;`,
			entry.Kind, entry.SourceID, entry.TargetID, entry.Reason, now.Unix(),
		)
		return err
	})
}

// RemoveBlocklistEntry deletes a blocklist entry.
func (s *Store) RemoveBlocklistEntry(ctx context.Context, kind, sourceID, targetID string) (bool, error) {
	var removed bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM vrcitems_blocklist WHERE kind = ? AND source_id = ? AND target_id = ?;`,
			kind, sourceID, targetID,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		removed = n > 0
		return nil
	})
	return removed, err
}

// ListBlocklist lists blocklist entries, optionally filtered by sourceID (all if empty).
func (s *Store) ListBlocklist(ctx context.Context, sourceID string) ([]BlocklistEntry, error) {
	var rows *sql.Rows
	var err error
	if sourceID == "" {
		rows, err = s.bots.reader.QueryContext(ctx,
			`SELECT kind, source_id, target_id, reason, created_at
			 FROM vrcitems_blocklist
			 ORDER BY source_id ASC, kind ASC, target_id ASC;`,
		)
	} else {
		rows, err = s.bots.reader.QueryContext(ctx,
			`SELECT kind, source_id, target_id, reason, created_at
			 FROM vrcitems_blocklist
			 WHERE source_id = ?
			 ORDER BY kind ASC, target_id ASC;`,
			sourceID,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list blocklist: %w", err)
	}
	defer rows.Close()

	var entries []BlocklistEntry
	for rows.Next() {
		var e BlocklistEntry
		var ts int64
		if err := rows.Scan(&e.Kind, &e.SourceID, &e.TargetID, &e.Reason, &ts); err != nil {
			return nil, fmt.Errorf("scan blocklist entry: %w", err)
		}
		e.CreatedAt = time.Unix(ts, 0).UTC()
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// ImportBoothKV atomically imports legacy vrc-item-bot-booth KV data into bots.db
// inside a single BEGIN IMMEDIATE transaction.
func (s *Store) ImportBoothKV(ctx context.Context, data BoothKVImportData, now time.Time) (BoothKVImportStats, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.Unix()
	var stats BoothKVImportStats

	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if len(data.KnownIDs) > 0 {
			stmt, err := tx.PrepareContext(ctx,
				`INSERT OR IGNORE INTO vrcitems_known (source_id, external_id, first_seen_at) VALUES ('booth', ?, ?);`,
			)
			if err != nil {
				return fmt.Errorf("prepare known insert: %w", err)
			}
			for _, id := range data.KnownIDs {
				if id == "" {
					continue
				}
				res, err := stmt.ExecContext(ctx, id, ts)
				if err != nil {
					_ = stmt.Close()
					return fmt.Errorf("insert known id %s: %w", id, err)
				}
				if n, _ := res.RowsAffected(); n > 0 {
					stats.KnownIDsImported++
				}
			}
			if err := stmt.Close(); err != nil {
				return err
			}
		}

		if len(data.Channels) > 0 {
			stmt, err := tx.PrepareContext(ctx,
				`INSERT INTO vrcitems_subscriptions (guild_id, channel_id, sources_json, image_mode, created_at, updated_at)
				 VALUES (?, ?, '["booth"]', 'safe', ?, ?)
				 ON CONFLICT(guild_id) DO UPDATE SET
				   channel_id = excluded.channel_id,
				   updated_at = excluded.updated_at;`,
			)
			if err != nil {
				return fmt.Errorf("prepare subscription upsert: %w", err)
			}
			for guildID, channelID := range data.Channels {
				if guildID == "" || channelID == "" {
					continue
				}
				if _, err := stmt.ExecContext(ctx, guildID, channelID, ts, ts); err != nil {
					_ = stmt.Close()
					return fmt.Errorf("upsert channel %s/%s: %w", guildID, channelID, err)
				}
				stats.SubscriptionsImported++
			}
			if err := stmt.Close(); err != nil {
				return err
			}
		}

		if data.LastCheck != nil || data.TotalCount != nil {
			var lastCheck sql.NullInt64
			if data.LastCheck != nil {
				lastCheck = sql.NullInt64{Int64: data.LastCheck.Unix(), Valid: true}
				stats.LastCheckImported = true
			}
			var totalCount sql.NullInt64
			if data.TotalCount != nil {
				totalCount = sql.NullInt64{Int64: *data.TotalCount, Valid: true}
				stats.TotalCountImported = true
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO vrcitems_source_state (source_id, last_check_at, total_count, consecutive_zero_count, updated_at)
				 VALUES ('booth', ?, ?, 0, ?)
				 ON CONFLICT(source_id) DO UPDATE SET
				   last_check_at = COALESCE(excluded.last_check_at, vrcitems_source_state.last_check_at),
				   total_count = COALESCE(excluded.total_count, vrcitems_source_state.total_count),
				   updated_at = excluded.updated_at;`,
				lastCheck, totalCount, ts,
			); err != nil {
				return fmt.Errorf("upsert booth state: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return BoothKVImportStats{}, err
	}
	return stats, nil
}
