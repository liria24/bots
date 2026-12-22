package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// BotStatusEntry represents a persisted bot status entry.
type BotStatusEntry struct {
	ID           int64
	BotName      string
	Message      string
	ActivityType int
	SetBy        string
	CreatedAt    time.Time
}

// ServiceAdminInput represents an admin record in an incoming sync snapshot.
type ServiceAdminInput struct {
	DiscordUserID string
	DisplayName   string
}

// ServiceAdminGrant represents an active persisted service admin grant.
type ServiceAdminGrant struct {
	ServiceID      string
	DiscordUserID  string
	DisplayName    string
	Revision       int64
	LeaseExpiresAt time.Time
	UpdatedAt      time.Time
}

// AdminSyncResult reports the outcome of applying a fenced admin snapshot.
type AdminSyncResult struct {
	Applied         bool
	Reason          string
	CurrentRevision int64
	ActiveCount     int
}

// NotificationRoute binds a (service_id, topic) route to a guild channel and optional webhook persona.
type NotificationRoute struct {
	ID           int64
	ServiceID    string
	Topic        string
	GuildID      string
	ChannelID    string
	WebhookID    string
	WebhookToken string
	CreatedBy    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// SaveBotStatus persists a bot status entry to bots.db.
func (s *Store) SaveBotStatus(ctx context.Context, entry BotStatusEntry) (BotStatusEntry, error) {
	now := entry.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var id int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO bot_statuses (bot_name, message, activity_type, set_by, created_at) VALUES (?, ?, ?, ?, ?);`,
			entry.BotName, entry.Message, entry.ActivityType, entry.SetBy, now.Unix(),
		)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return BotStatusEntry{}, fmt.Errorf("save bot status: %w", err)
	}
	entry.ID = id
	entry.CreatedAt = now
	return entry, nil
}

// LatestBotStatus retrieves the most recent status entry for botName.
func (s *Store) LatestBotStatus(ctx context.Context, botName string) (*BotStatusEntry, error) {
	rows, err := s.ListBotStatuses(ctx, botName, 1)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// ListBotStatuses lists recent status changes for botName, newest first.
func (s *Store) ListBotStatuses(ctx context.Context, botName string, limit int) ([]BotStatusEntry, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT id, bot_name, message, activity_type, set_by, created_at
		 FROM bot_statuses
		 WHERE bot_name = ?
		 ORDER BY created_at DESC, id DESC
		 LIMIT ?;`,
		botName, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list bot statuses: %w", err)
	}
	return collectRows(rows, func(r *sql.Rows) (BotStatusEntry, error) {
		var e BotStatusEntry
		var ts int64
		if err := r.Scan(&e.ID, &e.BotName, &e.Message, &e.ActivityType, &e.SetBy, &ts); err != nil {
			return BotStatusEntry{}, fmt.Errorf("scan bot status: %w", err)
		}
		e.CreatedAt = time.Unix(ts, 0).UTC()
		return e, nil
	})
}

// ApplyServiceAdminSnapshot applies a service admin snapshot if revision > last_applied_revision.
// Snapshots with revision <= last_applied_revision are idempotently ignored to prevent out-of-order
// worker isolates from resurrecting revoked admins.
func (s *Store) ApplyServiceAdminSnapshot(
	ctx context.Context,
	serviceID string,
	revision int64,
	admins []ServiceAdminInput,
	leaseExpiresAt time.Time,
	now time.Time,
) (AdminSyncResult, error) {
	if serviceID == "" {
		return AdminSyncResult{}, errors.New("serviceID must not be empty")
	}
	if revision <= 0 {
		return AdminSyncResult{}, errors.New("revision must be positive")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var result AdminSyncResult
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		var lastRev int64
		err := tx.QueryRowContext(ctx,
			`SELECT last_applied_revision FROM service_sync_state WHERE service_id = ?;`,
			serviceID,
		).Scan(&lastRev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("query sync state: %w", err)
		}
		if err == nil && revision <= lastRev {
			var count int
			if cErr := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM service_admins WHERE service_id = ? AND lease_expires_at > ?;`,
				serviceID, now.Unix(),
			).Scan(&count); cErr != nil {
				return fmt.Errorf("count active admins: %w", cErr)
			}
			result = AdminSyncResult{
				Applied:         false,
				Reason:          "stale_revision",
				CurrentRevision: lastRev,
				ActiveCount:     count,
			}
			return nil
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO service_sync_state (service_id, last_applied_revision, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(service_id) DO UPDATE SET
			   last_applied_revision = excluded.last_applied_revision,
			   updated_at = excluded.updated_at;`,
			serviceID, revision, now.Unix(),
		); err != nil {
			return fmt.Errorf("upsert sync state: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM service_admins WHERE service_id = ?;`, serviceID); err != nil {
			return fmt.Errorf("delete old service admins: %w", err)
		}

		seen := make(map[string]struct{}, len(admins))
		inserted := 0
		for _, a := range admins {
			if a.DiscordUserID == "" {
				continue
			}
			if _, dup := seen[a.DiscordUserID]; dup {
				continue
			}
			seen[a.DiscordUserID] = struct{}{}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO service_admins (service_id, discord_user_id, display_name, revision, lease_expires_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?);`,
				serviceID, a.DiscordUserID, a.DisplayName, revision, leaseExpiresAt.Unix(), now.Unix(),
			); err != nil {
				return fmt.Errorf("insert service admin %s: %w", a.DiscordUserID, err)
			}
			inserted++
		}

		result = AdminSyncResult{
			Applied:         true,
			Reason:          "applied",
			CurrentRevision: revision,
			ActiveCount:     inserted,
		}
		return nil
	})
	if err != nil {
		return AdminSyncResult{}, err
	}
	return result, nil
}

// ListActiveServiceAdmins returns unexpired admins for a service.
func (s *Store) ListActiveServiceAdmins(ctx context.Context, serviceID string, now time.Time) ([]ServiceAdminGrant, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT service_id, discord_user_id, display_name, revision, lease_expires_at, updated_at
		 FROM service_admins
		 WHERE service_id = ? AND lease_expires_at > ?
		 ORDER BY discord_user_id ASC;`,
		serviceID, now.Unix(),
	)
	if err != nil {
		return nil, fmt.Errorf("list service admins: %w", err)
	}
	defer rows.Close()
	return scanAdminGrants(rows)
}

// ListAuthorizedServicesForUser returns unexpired service admin grants for a Discord user.
func (s *Store) ListAuthorizedServicesForUser(ctx context.Context, discordUserID string, now time.Time) ([]ServiceAdminGrant, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT service_id, discord_user_id, display_name, revision, lease_expires_at, updated_at
		 FROM service_admins
		 WHERE discord_user_id = ? AND lease_expires_at > ?
		 ORDER BY service_id ASC;`,
		discordUserID, now.Unix(),
	)
	if err != nil {
		return nil, fmt.Errorf("list user authorized services: %w", err)
	}
	defer rows.Close()
	return scanAdminGrants(rows)
}

// IsServiceAdmin reports whether discordUserID currently holds an unexpired admin lease for serviceID.
func (s *Store) IsServiceAdmin(ctx context.Context, serviceID, discordUserID string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var count int
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM service_admins
		 WHERE service_id = ? AND discord_user_id = ? AND lease_expires_at > ?;`,
		serviceID, discordUserID, now.Unix(),
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check service admin: %w", err)
	}
	return count > 0, nil
}

func scanAdminGrants(rows *sql.Rows) ([]ServiceAdminGrant, error) {
	return collectRows(rows, func(r *sql.Rows) (ServiceAdminGrant, error) {
		var g ServiceAdminGrant
		var exp, upd int64
		if err := r.Scan(&g.ServiceID, &g.DiscordUserID, &g.DisplayName, &g.Revision, &exp, &upd); err != nil {
			return ServiceAdminGrant{}, fmt.Errorf("scan admin grant: %w", err)
		}
		g.LeaseExpiresAt = time.Unix(exp, 0).UTC()
		g.UpdatedAt = time.Unix(upd, 0).UTC()
		return g, nil
	})
}

// UpsertNotificationRoute creates or updates a notification route.
func (s *Store) UpsertNotificationRoute(ctx context.Context, route NotificationRoute) (NotificationRoute, error) {
	now := time.Now().UTC()
	if route.CreatedAt.IsZero() {
		route.CreatedAt = now
	}
	route.UpdatedAt = now

	var id int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO notification_routes
			   (service_id, topic, guild_id, channel_id, webhook_id, webhook_token, created_by, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(service_id, topic, guild_id, channel_id) DO UPDATE SET
			   webhook_id = excluded.webhook_id,
			   webhook_token = excluded.webhook_token,
			   created_by = excluded.created_by,
			   updated_at = excluded.updated_at;`,
			route.ServiceID, route.Topic, route.GuildID, route.ChannelID,
			route.WebhookID, route.WebhookToken, route.CreatedBy,
			route.CreatedAt.Unix(), route.UpdatedAt.Unix(),
		)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx,
			`SELECT id FROM notification_routes WHERE service_id = ? AND topic = ? AND guild_id = ? AND channel_id = ?;`,
			route.ServiceID, route.Topic, route.GuildID, route.ChannelID,
		).Scan(&id)
	})
	if err != nil {
		return NotificationRoute{}, fmt.Errorf("upsert notification route: %w", err)
	}
	route.ID = id
	return route, nil
}

// DeleteNotificationRoute deletes matching routes. If channelID is empty, deletes all channels for (serviceID, topic, guildID).
func (s *Store) DeleteNotificationRoute(ctx context.Context, serviceID, topic, guildID, channelID string) (int64, error) {
	var deleted int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if channelID != "" {
			res, err = tx.ExecContext(ctx,
				`DELETE FROM notification_routes WHERE service_id = ? AND topic = ? AND guild_id = ? AND channel_id = ?;`,
				serviceID, topic, guildID, channelID,
			)
		} else {
			res, err = tx.ExecContext(ctx,
				`DELETE FROM notification_routes WHERE service_id = ? AND topic = ? AND guild_id = ?;`,
				serviceID, topic, guildID,
			)
		}
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("delete notification route: %w", err)
	}
	return deleted, nil
}

// ListNotificationRoutes lists routes, optionally filtered by serviceID (all if empty).
func (s *Store) ListNotificationRoutes(ctx context.Context, serviceID string) ([]NotificationRoute, error) {
	var rows *sql.Rows
	var err error
	if serviceID == "" {
		rows, err = s.bots.reader.QueryContext(ctx,
			`SELECT id, service_id, topic, guild_id, channel_id, webhook_id, webhook_token, created_by, created_at, updated_at
			 FROM notification_routes
			 ORDER BY service_id ASC, topic ASC, id ASC;`,
		)
	} else {
		rows, err = s.bots.reader.QueryContext(ctx,
			`SELECT id, service_id, topic, guild_id, channel_id, webhook_id, webhook_token, created_by, created_at, updated_at
			 FROM notification_routes
			 WHERE service_id = ?
			 ORDER BY topic ASC, id ASC;`,
			serviceID,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list notification routes: %w", err)
	}
	defer rows.Close()
	return scanNotificationRoutes(rows)
}

// ResolveNotificationRoutes resolves matching routes in strict fallback order:
// (serviceID, topic) -> (serviceID, "*") -> ("*", topic) -> ("*", "*").
func (s *Store) ResolveNotificationRoutes(ctx context.Context, serviceID, topic string) ([]NotificationRoute, error) {
	rawCandidates := [][2]string{
		{serviceID, topic},
		{serviceID, "*"},
		{"*", topic},
		{"*", "*"},
	}
	seen := make(map[[2]string]struct{}, 4)
	for _, pair := range rawCandidates {
		if _, dup := seen[pair]; dup {
			continue
		}
		seen[pair] = struct{}{}
		rows, err := s.bots.reader.QueryContext(ctx,
			`SELECT id, service_id, topic, guild_id, channel_id, webhook_id, webhook_token, created_by, created_at, updated_at
			 FROM notification_routes
			 WHERE service_id = ? AND topic = ?
			 ORDER BY id ASC;`,
			pair[0], pair[1],
		)
		if err != nil {
			return nil, fmt.Errorf("resolve notification routes (%s, %s): %w", pair[0], pair[1], err)
		}
		routes, scanErr := scanNotificationRoutes(rows)
		_ = rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		if len(routes) > 0 {
			return routes, nil
		}
	}
	return nil, nil
}

func scanNotificationRoutes(rows *sql.Rows) ([]NotificationRoute, error) {
	return collectRows(rows, func(r *sql.Rows) (NotificationRoute, error) {
		var route NotificationRoute
		var createdAt, updatedAt int64
		if err := r.Scan(
			&route.ID, &route.ServiceID, &route.Topic, &route.GuildID, &route.ChannelID,
			&route.WebhookID, &route.WebhookToken, &route.CreatedBy, &createdAt, &updatedAt,
		); err != nil {
			return NotificationRoute{}, fmt.Errorf("scan notification route: %w", err)
		}
		route.CreatedAt = time.Unix(createdAt, 0).UTC()
		route.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		return route, nil
	})
}
