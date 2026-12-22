package authz

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/store"
)

const (
	// DefaultLeaseTTL keeps synced service admins authorized across transient daily cron failures.
	DefaultLeaseTTL = 7 * 24 * time.Hour
	minLeaseTTL     = time.Hour
	maxLeaseTTL     = 30 * 24 * time.Hour
)

// Tier represents a Discord user's administrative privilege level in liria.
type Tier string

const (
	TierNone         Tier = "none"
	TierServiceAdmin Tier = "service_admin"
	TierOwner        Tier = "owner"
)

// Authorizer enforces two-tier RBAC combining Discord Application Owner / Team
// membership with monotonically fenced service admin snapshots in SQLite.
type Authorizer struct {
	store        store.LiriaStore
	nowFn        func() time.Time
	staticOwners map[snowflake.ID]struct{}

	mu     sync.RWMutex
	owners map[snowflake.ID]struct{}
}

// NewAuthorizer initializes an Authorizer with optional static fallback owner IDs.
func NewAuthorizer(st store.LiriaStore, fallbackOwners []snowflake.ID, nowFn func() time.Time) *Authorizer {
	if nowFn == nil {
		nowFn = time.Now
	}
	staticOwners := make(map[snowflake.ID]struct{}, len(fallbackOwners))
	owners := make(map[snowflake.ID]struct{}, len(fallbackOwners))
	for _, id := range fallbackOwners {
		if id != 0 {
			staticOwners[id] = struct{}{}
			owners[id] = struct{}{}
		}
	}
	return &Authorizer{
		store:        st,
		nowFn:        nowFn,
		staticOwners: staticOwners,
		owners:       owners,
	}
}

// SyncApplication refreshes Tier 1 Owners from static fallback owners, the Discord Application's Owner,
// and accepted Team owners/admins (explicitly excluding developer and read_only team members).
func (a *Authorizer) SyncApplication(app *discord.Application) {
	if a == nil || app == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	rebuilt := make(map[snowflake.ID]struct{}, len(a.staticOwners)+4)
	for id := range a.staticOwners {
		rebuilt[id] = struct{}{}
	}
	if app.Owner != nil && app.Owner.ID != 0 {
		rebuilt[app.Owner.ID] = struct{}{}
	}
	if app.Team != nil {
		if app.Team.OwnerID != 0 {
			rebuilt[app.Team.OwnerID] = struct{}{}
		}
		for _, m := range app.Team.Members {
			if m.MembershipState != discord.MembershipStateAccepted || m.User.ID == 0 {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(string(m.Role)))
			if role == string(discord.TeamRoleAdmin) || role == "owner" {
				rebuilt[m.User.ID] = struct{}{}
			}
		}
	}
	a.owners = rebuilt
}

// IsOwner returns true if userID is a Tier 1 Application Owner.
func (a *Authorizer) IsOwner(userID snowflake.ID) bool {
	if a == nil || userID == 0 {
		return false
	}
	a.mu.RLock()
	_, ok := a.owners[userID]
	a.mu.RUnlock()
	return ok
}

// OwnerIDs returns all known Tier 1 Owner snowflake IDs.
func (a *Authorizer) OwnerIDs() []snowflake.ID {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]snowflake.ID, 0, len(a.owners))
	for id := range a.owners {
		out = append(out, id)
	}
	return out
}

// ApplyAdminSnapshot atomically applies a service admin snapshot if revision > last_applied_revision.
func (a *Authorizer) ApplyAdminSnapshot(
	ctx context.Context,
	serviceID string,
	revision int64,
	admins []store.ServiceAdminInput,
	leaseTTL time.Duration,
) (store.AdminSyncResult, error) {
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	} else if leaseTTL < minLeaseTTL {
		leaseTTL = minLeaseTTL
	} else if leaseTTL > maxLeaseTTL {
		leaseTTL = maxLeaseTTL
	}
	now := a.nowFn().UTC()
	return a.store.ApplyServiceAdminSnapshot(ctx, serviceID, revision, admins, now.Add(leaseTTL), now)
}

// CanManageService checks whether userID can configure routes or send test notifications for serviceID.
// Global wildcard routes ("*") require Tier 1 Owner privileges.
func (a *Authorizer) CanManageService(ctx context.Context, userID snowflake.ID, serviceID string) (Tier, bool, error) {
	if a.IsOwner(userID) {
		return TierOwner, true, nil
	}
	svc := strings.TrimSpace(serviceID)
	if svc == "" || svc == "*" || a.store == nil {
		return TierNone, false, nil
	}
	ok, err := a.store.IsServiceAdmin(ctx, svc, userID.String(), a.nowFn().UTC())
	if err != nil {
		return TierNone, false, err
	}
	if ok {
		return TierServiceAdmin, true, nil
	}
	return TierNone, false, nil
}

// CanManageGuildRoute performs the Discord ManageGuild/Administrator permission double-check
// before binding a notification route to a guild channel.
func CanManageGuildRoute(perms discord.Permissions) bool {
	return perms.Has(discord.PermissionAdministrator) || perms.Has(discord.PermissionManageGuild)
}

// ListAuthorizedServices returns the user's owner flag and all active ServiceAdmin grants.
func (a *Authorizer) ListAuthorizedServices(ctx context.Context, userID snowflake.ID) (bool, []store.ServiceAdminGrant, error) {
	isOwner := a.IsOwner(userID)
	if a.store == nil {
		return isOwner, nil, nil
	}
	grants, err := a.store.ListAuthorizedServicesForUser(ctx, userID.String(), a.nowFn().UTC())
	if err != nil {
		return isOwner, nil, err
	}
	return isOwner, grants, nil
}
