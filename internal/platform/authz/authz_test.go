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
				{MembershipState: discord.MembershipStateAccepted, User: discord.User{ID: 103}},
				{MembershipState: discord.MembershipStateInvited, User: discord.User{ID: 104}},
			},
		},
	})

	for _, id := range []snowflake.ID{100, 101, 102, 103} {
		tier, ok, err := az.CanManageService(ctx, id, "*")
		if err != nil || !ok || tier != TierOwner {
			t.Fatalf("expected owner %s to manage wildcard, got tier=%s ok=%v err=%v", id, tier, ok, err)
		}
	}
	if az.IsOwner(104) {
		t.Fatal("invited team member must not be owner before accepting")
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
