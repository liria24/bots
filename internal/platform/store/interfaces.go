package store

import (
	"context"
	"time"
)

// AudioCacheStore abstracts tts_cache.db audio blob operations.
type AudioCacheStore interface {
	GetAudioCache(ctx context.Context, cacheKey string, now time.Time) (*AudioCacheEntry, error)
	PutAudioCache(ctx context.Context, entry AudioCacheEntry, maxBytes int64) error
}

// TTSConfigStore abstracts bots.db TTS configuration, user preferences, dictionary,
// speaker catalog, and active session persistence.
type TTSConfigStore interface {
	GetTTSGuildSettings(ctx context.Context, guildID string) (TTSGuildSettings, error)
	UpsertTTSGuildSettings(ctx context.Context, st TTSGuildSettings) error
	GetTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error)
	ResolveTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error)
	UpsertTTSUserPref(ctx context.Context, pref TTSUserPref) error
	InsertTTSUserPrefIfAbsent(ctx context.Context, pref TTSUserPref) (bool, error)
	ListGuildUserPrefs(ctx context.Context, guildID string) ([]TTSUserPref, error)
	DeleteTTSUserPref(ctx context.Context, guildID, userID string) (bool, error)
	DeleteAllTTSUserPrefs(ctx context.Context, guildID, userID string) (int64, error)
	ListTTSDictEntries(ctx context.Context, guildID string) ([]TTSDictEntry, error)
	CountTTSDictEntries(ctx context.Context, guildID string) (int, error)
	UpsertTTSDictEntry(ctx context.Context, entry TTSDictEntry) (TTSDictEntry, error)
	DeleteTTSDictEntry(ctx context.Context, guildID string, entryID int64) (bool, error)
	ListSpeakerCatalog(ctx context.Context) ([]SpeakerCatalogEntry, error)
	ReplaceSpeakerCatalog(ctx context.Context, entries []SpeakerCatalogEntry, now time.Time) error
	ReplaceSpeakerCatalogWithMeta(ctx context.Context, entries []SpeakerCatalogEntry, meta TTSCatalogMeta) error
	SaveTTSActiveSessions(ctx context.Context, sessions []TTSActiveSession) error
	DeleteTTSActiveSession(ctx context.Context, guildID string) error
	PopTTSActiveSession(ctx context.Context, guildID string) (*TTSActiveSession, error)
	ListTTSActiveSessions(ctx context.Context) ([]TTSActiveSession, error)
	GetTTSCatalogMeta(ctx context.Context) (*TTSCatalogMeta, error)
	UpsertTTSCatalogMeta(ctx context.Context, meta TTSCatalogMeta) error
}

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

// TelemetryStore abstracts bots.db TTS telemetry rollup persistence.
type TelemetryStore interface {
	InsertTTSTelemetryRollup(ctx context.Context, rows []TTSTelemetryRollupRow) error
	QueryTTSTelemetryRollup(ctx context.Context, since time.Time) ([]TTSTelemetryRollupRow, error)
	PruneTTSTelemetryRollup(ctx context.Context, cutoff time.Time) (int64, error)
}

var (
	_ AudioCacheStore = (*Store)(nil)
	_ TTSConfigStore  = (*Store)(nil)
	_ VRCItemsStore   = (*Store)(nil)
	_ LiriaStore      = (*Store)(nil)
	_ TelemetryStore  = (*Store)(nil)
)
