package store

import (
	"context"
	"time"
)

// VRCItemsStore abstracts bots.db vrc-items catalog tracking, subscriptions, and blocklist persistence.
type VRCItemsStore interface {
	LoadRecentKnownIDs(ctx context.Context, sourceID string, limit int) ([]string, error)
	MarkKnownItems(ctx context.Context, sourceID string, externalIDs []string, now time.Time) error
	CountKnownItems(ctx context.Context, sourceID string) (int64, error)
	GetSourceState(ctx context.Context, sourceID string) (*SourceState, error)
	UpdateSourceState(ctx context.Context, st SourceState) error
	UpsertSubscription(ctx context.Context, sub Subscription) (Subscription, error)
	GetSubscription(ctx context.Context, guildID string) (*Subscription, error)
	SetSubscriptionImageMode(ctx context.Context, guildID, mode string, now time.Time) (bool, error)
	DeleteSubscriptionByGuild(ctx context.Context, guildID string) (bool, error)
	DeleteSubscriptionByChannel(ctx context.Context, channelID string) (int64, error)
	ListSubscriptions(ctx context.Context) ([]Subscription, error)
	AddBlocklistEntry(ctx context.Context, entry BlocklistEntry) error
	RemoveBlocklistEntry(ctx context.Context, kind, sourceID, targetID string) (bool, error)
	ListBlocklist(ctx context.Context, sourceID string) ([]BlocklistEntry, error)
	ImportBoothKV(ctx context.Context, data BoothKVImportData, now time.Time) (BoothKVImportStats, error)
}

// LiriaStore abstracts bots.db liria bot statuses, admin grants, and notification routing.
type LiriaStore interface {
	SaveBotStatus(ctx context.Context, entry BotStatusEntry) (BotStatusEntry, error)
	LatestBotStatus(ctx context.Context, botName string) (*BotStatusEntry, error)
	ListBotStatuses(ctx context.Context, botName string, limit int) ([]BotStatusEntry, error)
	ApplyServiceAdminSnapshot(
		ctx context.Context,
		serviceID string,
		revision int64,
		admins []ServiceAdminInput,
		leaseExpiresAt time.Time,
		now time.Time,
	) (AdminSyncResult, error)
	ListActiveServiceAdmins(ctx context.Context, serviceID string, now time.Time) ([]ServiceAdminGrant, error)
	ListAuthorizedServicesForUser(ctx context.Context, discordUserID string, now time.Time) ([]ServiceAdminGrant, error)
	IsServiceAdmin(ctx context.Context, serviceID, discordUserID string, now time.Time) (bool, error)
	UpsertNotificationRoute(ctx context.Context, route NotificationRoute) (NotificationRoute, error)
	DeleteNotificationRoute(ctx context.Context, serviceID, topic, guildID, channelID string) (int64, error)
	ListNotificationRoutes(ctx context.Context, serviceID string) ([]NotificationRoute, error)
	ResolveNotificationRoutes(ctx context.Context, serviceID, topic string) ([]NotificationRoute, error)
}

var (
	_ VRCItemsStore = (*Store)(nil)
	_ LiriaStore    = (*Store)(nil)
)
