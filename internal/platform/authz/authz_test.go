package authz

import (
	"context"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/store"
)

func TestAuthorizerTwoTierRBACAndTeamSync(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	now := time.Unix(1750000000, 0).UTC()
	az := NewAuthorizer(st, []snowflake.ID{100}, func() time.Time { return now })

	az.SyncApplication(&discord.Application{
		Owner: &discord.User{ID: 101},
		Team: &discord.Team{
			OwnerID: 102,
			Members: []discord.TeamMember{
				{MembershipState: discord.MembershipStateAccepted, Role: discord.TeamRoleAdmin, User: discord.User{ID: 103}},
				{MembershipState: discord.MembershipStateAccepted, Role: discord.TeamRole("owner"), User: discord.User{ID: 105}},
				{MembershipState: discord.MembershipStateAccepted, Role: discord.TeamRoleDeveloper, User: discord.User{ID: 106}},
				{MembershipState: discord.MembershipStateAccepted, Role: discord.TeamRoleReadOnly, User: discord.User{ID: 107}},
				{MembershipState: discord.MembershipStateAccepted, User: discord.User{ID: 108}},
				{MembershipState: discord.MembershipStateInvited, Role: discord.TeamRoleAdmin, User: discord.User{ID: 104}},
			},
		},
	})

	for _, id := range []snowflake.ID{100, 101, 102, 103, 105} {
		tier, ok, err := az.CanManageService(ctx, id, "*")
		if err != nil || !ok || tier != TierOwner {
			t.Fatalf("expected owner %s to manage wildcard, got tier=%s ok=%v err=%v", id, tier, ok, err)
		}
	}
	for _, nonOwner := range []snowflake.ID{104, 106, 107, 108} {
		if az.IsOwner(nonOwner) {
			t.Fatalf("team member %s must not be TierOwner", nonOwner)
		}
	}

	// Re-syncing without removed team admin 103 must revoke 103 while keeping static owner 100.
	az.SyncApplication(&discord.Application{
		Owner: &discord.User{ID: 101},
		Team: &discord.Team{
			OwnerID: 102,
			Members: []discord.TeamMember{
				{MembershipState: discord.MembershipStateAccepted, Role: discord.TeamRole("owner"), User: discord.User{ID: 105}},
			},
		},
	})
	if az.IsOwner(103) {
		t.Fatal("removed team admin 103 must be revoked after SyncApplication")
	}
	if !az.IsOwner(100) {
		t.Fatal("static fallback owner 100 must be retained across SyncApplication")
	}

	// Sync service admins for avatio.
	res, err := az.ApplyAdminSnapshot(ctx, "avatio", 1, []store.ServiceAdminInput{
		{DiscordUserID: "200", DisplayName: "svc-admin"},
	}, 24*time.Hour)
	if err != nil || !res.Applied {
		t.Fatalf("apply snapshot: res=%+v err=%v", res, err)
	}

	// Service admin can manage avatio, NOT wildcard or other service.
	tier, ok, err := az.CanManageService(ctx, 200, "avatio")
	if err != nil || !ok || tier != TierServiceAdmin {
		t.Fatalf("expected service admin for avatio, got tier=%s ok=%v err=%v", tier, ok, err)
	}
	if _, ok, _ := az.CanManageService(ctx, 200, "*"); ok {
		t.Fatal("service admin must not manage wildcard route")
	}
	if _, ok, _ := az.CanManageService(ctx, 200, "other"); ok {
		t.Fatal("service admin must not manage other services")
	}

	// Double-check guild permission helper.
	if CanManageGuildRoute(discord.PermissionSendMessages) {
		t.Fatal("send messages alone must not pass ManageGuild check")
	}
	if !CanManageGuildRoute(discord.PermissionManageGuild) || !CanManageGuildRoute(discord.PermissionAdministrator) {
		t.Fatal("ManageGuild or Administrator must pass route permission check")
	}
}
