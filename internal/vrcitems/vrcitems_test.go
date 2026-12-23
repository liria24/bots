package vrcitems

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/store"
)

type fakeSource struct {
	id         string
	pages      map[int]FetchPageResult
	fetchCalls atomic.Int32
}

func (f *fakeSource) ID() string          { return f.id }
func (f *fakeSource) DisplayName() string { return "BOOTH" }
func (f *fakeSource) BrandColor() int     { return 0xFC4D50 }
func (f *fakeSource) FetchPage(_ context.Context, page int) (FetchPageResult, error) {
	f.fetchCalls.Add(1)
	if res, ok := f.pages[page]; ok {
		return res, nil
	}
	return FetchPageResult{}, nil
}

type fakeDiscordAPI struct {
	mu              sync.Mutex
	sentMessages    map[snowflake.ID][]discord.MessageCreate
	channels        map[snowflake.ID]discord.Channel
	guildChannels   map[snowflake.ID][]discord.GuildChannel
	guilds          map[snowflake.ID]*discord.RestGuild
	members         map[snowflake.ID]*discord.Member
	oauthUser       *discord.OAuth2User
	tokenResp       *discord.AccessTokenResponse
	dmChannelID     snowflake.ID
	createDMErr     error
	failChannel404  map[snowflake.ID]bool
	failChannel403  map[snowflake.ID]bool
	getChannelCalls atomic.Int32
}

func newFakeDiscordAPI() *fakeDiscordAPI {
	return &fakeDiscordAPI{
		sentMessages:   make(map[snowflake.ID][]discord.MessageCreate),
		channels:       make(map[snowflake.ID]discord.Channel),
		guildChannels:  make(map[snowflake.ID][]discord.GuildChannel),
		guilds:         make(map[snowflake.ID]*discord.RestGuild),
		members:        make(map[snowflake.ID]*discord.Member),
		failChannel404: make(map[snowflake.ID]bool),
		failChannel403: make(map[snowflake.ID]bool),
	}
}

func (f *fakeDiscordAPI) CreateMessage(channelID snowflake.ID, msg discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failChannel404[channelID] {
		return nil, &rest.Error{
			Response: &http.Response{StatusCode: http.StatusNotFound},
			Code:     rest.JSONErrorCodeUnknownChannel,
			Message:  "Unknown Channel",
		}
	}
	if f.failChannel403[channelID] {
		return nil, &rest.Error{
			Response: &http.Response{StatusCode: http.StatusForbidden},
			Code:     rest.JSONErrorCodeMissingAccess,
			Message:  "Missing Access",
		}
	}
	f.sentMessages[channelID] = append(f.sentMessages[channelID], msg)
	return &discord.Message{}, nil
}

func (f *fakeDiscordAPI) GetChannel(channelID snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	f.getChannelCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failChannel404[channelID] {
		return nil, &rest.Error{
			Response: &http.Response{StatusCode: http.StatusNotFound},
			Code:     rest.JSONErrorCodeUnknownChannel,
			Message:  "Unknown Channel",
		}
	}
	if ch, ok := f.channels[channelID]; ok {
		return ch, nil
	}
	return makeTextChannel(channelID, 1000, false), nil
}

func (f *fakeDiscordAPI) GetGuildChannels(guildID snowflake.ID, _ ...rest.RequestOpt) ([]discord.GuildChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.guildChannels[guildID], nil
}

func (f *fakeDiscordAPI) GetAccessToken(_ snowflake.ID, _ string, _ string, _ string, _ ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenResp, nil
}

func (f *fakeDiscordAPI) GetCurrentUser(_ string, _ ...rest.RequestOpt) (*discord.OAuth2User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.oauthUser != nil {
		return f.oauthUser, nil
	}
	return &discord.OAuth2User{User: discord.User{ID: 4242}}, nil
}

func (f *fakeDiscordAPI) GetGuild(guildID snowflake.ID, _ bool, _ ...rest.RequestOpt) (*discord.RestGuild, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if g, ok := f.guilds[guildID]; ok {
		return g, nil
	}
	return nil, &rest.Error{
		Response: &http.Response{StatusCode: http.StatusNotFound},
		Code:     rest.JSONErrorCodeUnknownGuild,
		Message:  "Unknown Guild",
	}
}

func (f *fakeDiscordAPI) GetMember(_ snowflake.ID, userID snowflake.ID, _ ...rest.RequestOpt) (*discord.Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.members[userID]; ok {
		return m, nil
	}
	return nil, &rest.Error{
		Response: &http.Response{StatusCode: http.StatusNotFound},
		Code:     rest.JSONErrorCodeMissingAccess,
		Message:  "Unknown Member",
	}
}

func (f *fakeDiscordAPI) CreateDMChannel(_ snowflake.ID, _ ...rest.RequestOpt) (*discord.DMChannel, error) {
	f.mu.Lock()
	err := f.createDMErr
	id := f.dmChannelID
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if id == 0 {
		id = 9001
	}
	var dm discord.DMChannel
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","type":1}`, id)), &dm)
	return &dm, nil
}

func makeTextChannel(id, guildID snowflake.ID, nsfw bool) discord.GuildTextChannel {
	var ch discord.GuildTextChannel
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","guild_id":"%s","type":0,"name":"updates","nsfw":%v}`, id, guildID, nsfw)), &ch)
	return ch
}

func makeForumChannel(id, guildID snowflake.ID) discord.GuildForumChannel {
	var ch discord.GuildForumChannel
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","guild_id":"%s","type":15,"name":"forum"}`, id, guildID)), &ch)
	return ch
}

func TestKnownRingAndFullPageOneScanWithBurstTraversal(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	// Seed known items so Poller is not in bootstrap mode.
	seedIDs := []string{"known-top"}
	for i := 0; i < 10; i++ {
		seedIDs = append(seedIDs, fmt.Sprintf("known-p2-%d", i))
	}
	if err := st.MarkKnownItems(ctx, "booth", seedIDs, time.Now()); err != nil {
		t.Fatalf("seed known: %v", err)
	}

	// Build full 60-item page 1 where index 0 is known ("known-top") — proving page 1 MUST NOT stop early —
	// and tail contains unseen items so page 2 is traversed until 10 consecutive known IDs!
	p1 := make([]CatalogItem, 60)
	p1[0] = CatalogItem{SourceID: "booth", ExternalID: "known-top", Title: "Top Known", Price: "¥ 0", URL: "https://booth.pm/ja/items/1"}
	for i := 1; i < 60; i++ {
		p1[i] = CatalogItem{SourceID: "booth", ExternalID: fmt.Sprintf("p1-%d", i), Title: fmt.Sprintf("Item %d", i), Price: "¥ 100", URL: "https://booth.pm/ja/items/2"}
	}

	p2 := []CatalogItem{
		{SourceID: "booth", ExternalID: "p2-new-1", Title: "Burst P2", Price: "¥ 200", URL: "https://booth.pm/ja/items/3"},
	}
	for i := 0; i < 10; i++ {
		p2 = append(p2, CatalogItem{SourceID: "booth", ExternalID: fmt.Sprintf("known-p2-%d", i), Title: "Known P2", Price: "¥ 0", URL: "https://booth.pm/ja/items/4"})
	}
	// Item after 10 consecutive known IDs on page 2 should NOT be scanned because burst stops at 10 consecutive known.
	p2 = append(p2, CatalogItem{SourceID: "booth", ExternalID: "p2-after-stop", Title: "Should Stop", Price: "¥ 0", URL: "https://booth.pm/ja/items/5"})

	src := &fakeSource{
		id: "booth",
		pages: map[int]FetchPageResult{
			1: {Items: p1},
			2: {Items: p2},
			3: {Items: []CatalogItem{{SourceID: "booth", ExternalID: "p3-never", Title: "Never", Price: "¥ 0", URL: "https://booth.pm/ja/items/6"}}},
		},
	}

	var delivered []CatalogItem
	poller, err := NewPoller(ctx, src, st, nil, nil,
		WithJitterFunc(func() time.Duration { return 0 }),
		WithBroadcaster(func(_ context.Context, _ ItemSource, items []CatalogItem) error {
			delivered = append(delivered, items...)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	summary, nextWait, err := poller.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	// 59 unseen on page 1 + 1 unseen on page 2 = 60 new items (>35 => 5m burst interval!).
	if summary.NewCount != 60 || len(delivered) != 60 {
		t.Fatalf("expected 60 new items across page1+page2, got summary=%+v delivered=%d", summary, len(delivered))
	}
	if nextWait != 5*time.Minute {
		t.Fatalf("expected 5m burst interval for >35 new items, got %v", nextWait)
	}
	if src.fetchCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 page fetches (stopped on page 2 after 10 consecutive known), got %d", src.fetchCalls.Load())
	}
}

func TestSilentZeroItemAlertAndAdaptiveIntervalAndManualCache(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	now := time.Unix(1750000000, 0).UTC()
	src := &fakeSource{
		id:    "booth",
		pages: map[int]FetchPageResult{1: {Items: nil}},
	}

	var alerted int
	poller, err := NewPoller(ctx, src, st, nil, nil,
		WithClock(func() time.Time { return now }),
		WithJitterFunc(func() time.Duration { return 0 }),
		WithAlertFunc(func(_ context.Context, _ string, streak int) { alerted = streak }),
	)
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	for i := 1; i <= 3; i++ {
		_, _, err := poller.PollOnce(ctx)
		if err != nil {
			t.Fatalf("poll %d: %v", i, err)
		}
	}
	if alerted != 3 {
		t.Fatalf("expected silent selector breakage alert at streak 3, got %d", alerted)
	}

	// Now return items -> streak resets and CheckNow caches result for 3 minutes.
	src.pages[1] = FetchPageResult{Items: []CatalogItem{
		{SourceID: "booth", ExternalID: "it-1", Title: "Avatar", Price: "¥ 1,000", URL: "https://booth.pm/ja/items/1"},
	}}
	callsBefore := src.fetchCalls.Load()
	s1, err := poller.CheckNow(ctx)
	if err != nil || s1.Cached {
		t.Fatalf("first CheckNow failed: s=%+v err=%v", s1, err)
	}
	s2, err := poller.CheckNow(ctx)
	if err != nil || !s2.Cached {
		t.Fatalf("second CheckNow within 3m must return cached=true: s=%+v err=%v", s2, err)
	}
	if src.fetchCalls.Load() != callsBefore+1 {
		t.Fatalf("expected only 1 upstream fetch during 3m manual cache window")
	}
}

func TestNSFWSafetyAndBlocklistAnd404Purge(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	// Block shop "bad-shop".
	if err := st.AddBlocklistEntry(ctx, store.BlocklistEntry{Kind: "shop", SourceID: "booth", TargetID: "bad-shop"}); err != nil {
		t.Fatalf("add blocklist: %v", err)
	}
	sf := NewSafetyFilter(st, nil, nil)
	filtered, err := sf.FilterItems(ctx, []CatalogItem{
		{SourceID: "booth", ExternalID: "1", ShopID: "bad-shop", Title: "Blocked"},
		{SourceID: "booth", ExternalID: "2", ShopID: "good-shop", Title: "R-18 Test Avatar", ThumbnailURL: "https://img.example/nsfw.jpg"},
	})
	if err != nil || len(filtered) != 1 || filtered[0].ExternalID != "2" {
		t.Fatalf("unexpected blocklist filter result: %+v err=%v", filtered, err)
	}

	// Safe mode in non-NSFW channel suppresses caution thumbnail; NSFW channel shows it.
	showSafe, reason := ShouldShowImage(filtered[0], false, ImageModeSafe)
	if showSafe || reason != "nsfw_caution" {
		t.Fatalf("expected thumbnail suppressed in non-NSFW safe mode, got show=%v reason=%s", showSafe, reason)
	}
	showNSFW, _ := ShouldShowImage(filtered[0], true, ImageModeSafe)
	if !showNSFW {
		t.Fatal("expected thumbnail allowed in NSFW channel")
	}

	// Broadcaster: batching + 404 immediate purge.
	_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g1", ChannelID: "111", Sources: []string{"booth"}, ImageMode: ImageModeSafe})
	_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g2", ChannelID: "222", Sources: []string{"booth"}, ImageMode: ImageModeSafe})

	api := newFakeDiscordAPI()
	api.channels[111] = makeTextChannel(111, 1, false)
	api.failChannel404[222] = true

	bc := NewBroadcaster(st, nil, WithBroadcastRate(1000))
	bc.SetClient(api)

	var batchItems []CatalogItem
	for i := 0; i < 12; i++ {
		batchItems = append(batchItems, CatalogItem{
			SourceID:     "booth",
			ExternalID:   fmt.Sprintf("item-%d", i),
			Title:        fmt.Sprintf("Safe Item %d", i),
			Price:        "¥ 500",
			ShopName:     "Good Shop",
			URL:          fmt.Sprintf("https://booth.pm/ja/items/%d", i),
			ThumbnailURL: "https://img.example/ok.png",
		})
	}
	if err := bc.Broadcast(ctx, &fakeSource{id: "booth"}, batchItems); err != nil {
		t.Fatalf("Broadcast: %v", err)
	}

	if len(api.sentMessages[111]) != 4 {
		t.Fatalf("expected 12 items packed into 4 V2 messages (3 cards each) on channel 111, got %d", len(api.sentMessages[111]))
	}
	for idx, m := range api.sentMessages[111] {
		if !m.Flags.Has(discord.MessageFlagIsComponentsV2) || !m.Flags.Has(discord.MessageFlagSuppressNotifications) {
			t.Fatalf("msg[%d] must set IS_COMPONENTS_V2 and SUPPRESS_NOTIFICATIONS, got flags=%v", idx, m.Flags)
		}
		if m.Content != "" || len(m.Embeds) != 0 {
			t.Fatalf("V2 msg[%d] must not set Content or Embeds", idx)
		}
		total, maxOverflow := inspectV2MessageComponents(t, m.Components)
		if total > 40 || maxOverflow > 8 {
			t.Fatalf("msg[%d] exceeds V2 limits: total=%d overflow=%d", idx, total, maxOverflow)
		}
	}
	if sub2, err := st.GetSubscription(ctx, "g2"); err != nil || sub2 != nil {
		t.Fatalf("expected g2 purged immediately on 404/10003, got sub=%+v err=%v", sub2, err)
	}
}

func TestOnboardingPathADeliversDMSetupCardAndCancelsDebounce(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	api := newFakeDiscordAPI()
	ch555 := makeTextChannel(555, 777, false)
	api.channels[555] = ch555
	api.guildChannels[777] = []discord.GuildChannel{ch555}
	api.guilds[777] = &discord.RestGuild{
		Guild: discord.Guild{
			ID:              777,
			Name:            "VRChat テストサーバー",
			OwnerID:         4242,
			SystemChannelID: func() *snowflake.ID { id := snowflake.ID(555); return &id }(),
		},
		Roles: []discord.Role{
			{ID: 777, Permissions: discord.PermissionViewChannel},
			{ID: 1001, Permissions: discord.PermissionManageGuild},
		},
	}
	api.oauthUser = &discord.OAuth2User{User: discord.User{ID: 4242, Username: "owner"}}
	api.dmChannelID = 9001
	api.tokenResp = &discord.AccessTokenResponse{AccessToken: "ephemeral-access-token"}

	mgr := NewOnboardingManager(st, 999, "secret", "https://bot.example/oauth/vrc-items/callback", "hmac-secret", nil,
		WithDebounceDelay(80*time.Millisecond),
	)
	defer mgr.Shutdown()
	mgr.SetRestClient(api)
	mgr.SetBotAvatarURL("https://cdn.discordapp.com/avatars/999/icon.png")

	authURL, err := mgr.BuildAuthorizeURL("state-1")
	if err != nil {
		t.Fatalf("BuildAuthorizeURL: %v", err)
	}
	if !strings.Contains(authURL, "identify") || strings.Contains(authURL, "webhook.incoming") {
		t.Fatalf("expected authorize URL to use identify without webhook.incoming, got %s", authURL)
	}

	// Simulate GUILD_CREATE arriving before OAuth callback.
	ch555ID := snowflake.ID(555)
	mgr.ScheduleGuildOnboarding(777, &ch555ID)

	res, err := mgr.HandleOAuthCallback(ctx, "auth-code-1", 777)
	if err != nil {
		t.Fatalf("HandleOAuthCallback: %v", err)
	}
	if !res.DMDelivered || res.DMChannelID != 9001 || res.DMFallbackToGuild || res.GuildName != "VRChat テストサーバー" {
		t.Fatalf("unexpected OAuthResult: %+v", res)
	}

	api.mu.Lock()
	dmMsgs := api.sentMessages[9001]
	api.mu.Unlock()
	if len(dmMsgs) != 1 {
		t.Fatalf("expected 1 DM setup card, got %d", len(dmMsgs))
	}
	if !dmMsgs[0].Flags.Has(discord.MessageFlagIsComponentsV2) || dmMsgs[0].Content != "" || len(dmMsgs[0].Embeds) != 0 {
		t.Fatalf("DM setup card must be pure Components V2: flags=%v", dmMsgs[0].Flags)
	}
	if total, overflow := inspectV2MessageComponents(t, dmMsgs[0].Components); total > 40 || overflow > 8 {
		t.Fatalf("DM setup card exceeds V2 limits: total=%d overflow=%d", total, overflow)
	}

	// Wait past Path B debounce window -> MUST NOT send duplicate setup card in guild channel.
	time.Sleep(150 * time.Millisecond)
	api.mu.Lock()
	guildMsgs := api.sentMessages[555]
	api.mu.Unlock()
	if len(guildMsgs) != 0 {
		t.Fatalf("expected no duplicate fallback setup card in guild channel, got %d", len(guildMsgs))
	}

	// Non-manager user attempting callback with forged guild_id must be rejected.
	api.oauthUser = &discord.OAuth2User{User: discord.User{ID: 7777, Username: "outsider"}}
	api.members[7777] = &discord.Member{User: discord.User{ID: 7777}, RoleIDs: nil}
	if _, err := mgr.HandleOAuthCallback(ctx, "auth-code-2", 777); !errors.Is(err, ErrGuildManagePermissionRequired) {
		t.Fatalf("expected ErrGuildManagePermissionRequired for non-manager, got %v", err)
	}

	// Member with ManageGuild role IS allowed; DM failure falls back to guild text channel.
	api.oauthUser = &discord.OAuth2User{User: discord.User{ID: 8888, Username: "manager"}}
	api.members[8888] = &discord.Member{User: discord.User{ID: 8888}, RoleIDs: []snowflake.ID{1001}}
	api.createDMErr = &rest.Error{
		Response: &http.Response{StatusCode: http.StatusForbidden},
		Code:     rest.JSONErrorCodeCannotSendMessagesToThisUser,
		Message:  "Cannot send messages to this user",
	}
	resFallback, err := mgr.HandleOAuthCallback(ctx, "auth-code-3", 777)
	if err != nil {
		t.Fatalf("HandleOAuthCallback fallback: %v", err)
	}
	if resFallback.DMDelivered || !resFallback.DMFallbackToGuild || resFallback.FallbackChannelID != 555 || resFallback.FallbackChannelName != "updates" {
		t.Fatalf("expected guild fallback result, got %+v", resFallback)
	}
	api.mu.Lock()
	fallbackMsgs := api.sentMessages[555]
	api.mu.Unlock()
	if len(fallbackMsgs) != 1 || !fallbackMsgs[0].Flags.Has(discord.MessageFlagIsComponentsV2) {
		t.Fatalf("expected 1 V2 fallback setup card in channel 555, got %d", len(fallbackMsgs))
	}

	// Verify existing subscription pre-selection & pagination on >25 channels.
	var many []discord.GuildChannel
	var cat discord.GuildCategoryChannel
	_ = json.Unmarshal([]byte(`{"id":"100","guild_id":"777","type":4,"name":"お知らせ","position":1}`), &cat)
	many = append(many, cat)
	for i := 0; i < 30; i++ {
		var ch discord.GuildTextChannel
		_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%d","guild_id":"777","type":0,"name":"ch-%02d","position":%d,"parent_id":"100"}`, 2000+i, i, i)), &ch)
		many = append(many, ch)
	}
	var uncat discord.GuildTextChannel
	_ = json.Unmarshal([]byte(`{"id":"1500","guild_id":"777","type":0,"name":"general","position":0}`), &uncat)
	many = append(many, uncat)

	sorted := CollectNotificationChannelOptions(many)
	if len(sorted) != 31 || sorted[0].ID != 1500 || sorted[1].ID != 2000 || sorted[1].CategoryName != "お知らせ" {
		t.Fatalf("unexpected sorted channel options: len=%d first=%+v second=%+v", len(sorted), sorted[0], sorted[1])
	}
	dmPaged := BuildDMSetupCardMessage(DMSetupCardState{
		GuildID:           777,
		GuildName:         "Large Guild",
		Channels:          sorted,
		SelectedChannelID: 2028,
		ImageMode:         ImageModeTextOnly,
		Page:              1,
		AvatarURL:         "https://cdn.discordapp.com/avatars/999/icon.png",
	})
	if total, overflow := inspectV2MessageComponents(t, dmPaged.Components); total > 40 || overflow > 8 {
		t.Fatalf("paged DM card exceeds V2 limits: total=%d overflow=%d", total, overflow)
	}
	for _, cid := range []string{
		BuildDMChannelSelectCustomID(777, ImageModeSafe, 1),
		BuildDMModeSelectCustomID(777, 2028, 1),
		BuildDMPageCustomID(false, 777, 2028, ImageModeAlways, 0),
		BuildDMPageCustomID(true, 777, 2028, ImageModeTextOnly, 2),
		BuildDMConfirmCustomID(777, 2028, ImageModeTextOnly),
	} {
		if _, ok := ParseDMSetupCustomID(cid); !ok || !IsDMSetupCustomID(cid) {
			t.Fatalf("ParseDMSetupCustomID failed round-trip for %q", cid)
		}
	}

	// Verify BuildInstallConfirmMessage with and without avatar URL, zero dev jargon.
	for _, av := range []string{"", "https://cdn.discordapp.com/avatars/999/icon.png"} {
		confirm := BuildInstallConfirmMessage(555, ImageModeSafe, av)
		if !confirm.Flags.Has(discord.MessageFlagIsComponentsV2) || confirm.Content != "" || len(confirm.Embeds) != 0 {
			t.Fatalf("install confirm must be pure V2 (avatar=%q)", av)
		}
		if total, overflow := inspectV2MessageComponents(t, confirm.Components); total > 40 || overflow > 8 {
			t.Fatalf("install confirm exceeds V2 limits: total=%d overflow=%d", total, overflow)
		}
		rawConfirm, _ := json.Marshal(confirm.Components)
		sc := string(rawConfirm)
		for _, forbidden := range []string{"Bot トークン", "画像表示ポリシー", "Webhook", "webhook"} {
			if strings.Contains(sc, forbidden) {
				t.Fatalf("install confirm leaked developer term %q: %s", forbidden, sc)
			}
		}
		if av == "" && strings.Contains(sc, `"type":9`) {
			t.Fatalf("install confirm without avatar must not emit Section: %s", sc)
		}
		if av != "" && !strings.Contains(sc, `"type":9`) {
			t.Fatalf("install confirm with avatar should emit Section: %s", sc)
		}
	}

	// Empty channel list must not emit an empty StringSelectMenu.
	emptyDM := BuildDMSetupCardMessage(DMSetupCardState{
		GuildID:   777,
		GuildName: "No Channels Guild",
		Channels:  nil,
	})
	rawEmptyDM, _ := json.Marshal(emptyDM.Components)
	if strings.Contains(string(rawEmptyDM), `"type":3`) {
		t.Fatalf("empty channel DM card must not emit StringSelectMenu: %s", string(rawEmptyDM))
	}
}

func TestPollerChronologicalOrderSerializationAndDetachedCommit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	if err := st.MarkKnownItems(ctx, "booth", []string{"old-known"}, time.Now()); err != nil {
		t.Fatalf("seed known: %v", err)
	}

	broadcastGate := make(chan struct{})
	broadcastStarted := make(chan struct{})
	var broadcastCalls atomic.Int32
	var delivered []CatalogItem

	src := &fakeSource{
		id: "booth",
		pages: map[int]FetchPageResult{
			1: {Items: []CatalogItem{
				{SourceID: "booth", ExternalID: "newest", Title: "Newest", Price: "¥ 300", URL: "https://booth.pm/ja/items/3"},
				{SourceID: "booth", ExternalID: "middle", Title: "Middle", Price: "¥ 200", URL: "https://booth.pm/ja/items/2"},
				{SourceID: "booth", ExternalID: "oldest", Title: "Oldest", Price: "¥ 100", URL: "https://booth.pm/ja/items/1"},
				{SourceID: "booth", ExternalID: "old-known", Title: "Known", Price: "¥ 0", URL: "https://booth.pm/ja/items/0"},
			}},
		},
	}

	poller, err := NewPoller(ctx, src, st, nil, nil,
		WithJitterFunc(func() time.Duration { return 0 }),
		WithBroadcastTimeout(5*time.Second),
		WithBroadcaster(func(bCtx context.Context, _ ItemSource, items []CatalogItem) error {
			broadcastCalls.Add(1)
			delivered = append([]CatalogItem(nil), items...)
			close(broadcastStarted)
			<-broadcastGate
			if bCtx.Err() != nil {
				return bCtx.Err()
			}
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	// Start PollOnce and concurrently call CheckNow with a short caller timeout -> both coalesce
	// via singleflight, and caller timeout MUST NOT abort broadcast or DB commit!
	pollDone := make(chan error, 1)
	go func() {
		_, _, pErr := poller.PollOnce(context.Background())
		pollDone <- pErr
	}()

	<-broadcastStarted
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if _, cErr := poller.CheckNow(shortCtx); !errors.Is(cErr, context.DeadlineExceeded) {
		t.Fatalf("expected caller CheckNow timeout, got %v", cErr)
	}

	close(broadcastGate)
	if pErr := <-pollDone; pErr != nil {
		t.Fatalf("PollOnce failed: %v", pErr)
	}

	if broadcastCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 coalesced broadcast, got %d", broadcastCalls.Load())
	}
	if len(delivered) != 3 || delivered[0].ExternalID != "oldest" || delivered[2].ExternalID != "newest" {
		t.Fatalf("expected chronological oldest->newest order, got %+v", delivered)
	}

	// Periodic PollOnce also populated the 3-minute cache so immediate CheckNow hits cache!
	cachedSum, cErr := poller.CheckNow(context.Background())
	if cErr != nil || !cachedSum.Cached || cachedSum.NewCount != 3 {
		t.Fatalf("expected cached summary from PollOnce, got %+v err=%v", cachedSum, cErr)
	}

	// DB rowid order must also preserve oldest->newest so LoadRecentKnownIDs stays chronological.
	knownIDs, err := st.LoadRecentKnownIDs(ctx, "booth", 10)
	if err != nil || len(knownIDs) != 4 || knownIDs[1] != "oldest" || knownIDs[3] != "newest" {
		t.Fatalf("expected chronological DB known IDs, got %+v err=%v", knownIDs, err)
	}
}

func TestSafetyNormalizationBroadcasterEfficiencyAnd403Strikes(t *testing.T) {
	// Fullwidth R18/NSFW must trigger; 裸足/裸眼 must NOT trigger.
	if !IsNSFWWarning(CatalogItem{Title: "【Ｒ１８】新作衣装"}) {
		t.Fatal("expected fullwidth 【Ｒ１８】 to trigger caution")
	}
	if !IsNSFWWarning(CatalogItem{Title: "ＮＳＦＷ差分"}) {
		t.Fatal("expected fullwidth ＮＳＦＷ to trigger caution")
	}
	if IsNSFWWarning(CatalogItem{Title: "裸足サンダル & 裸眼モデル"}) {
		t.Fatal("did not expect 裸足 / 裸眼 to trigger caution")
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g-ok", ChannelID: "101", Sources: []string{"booth"}, ImageMode: ImageModeSafe})
	_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g-403", ChannelID: "102", Sources: []string{"booth"}, ImageMode: ImageModeSafe})

	api := newFakeDiscordAPI()
	api.channels[101] = makeTextChannel(101, 1, false)
	api.channels[102] = makeTextChannel(102, 2, false)
	api.failChannel403[102] = true

	bc := NewBroadcaster(st, nil, WithBroadcastRate(1000), WithBroadcastWorkers(4), WithForbiddenStrikeLimit(3))
	bc.SetClient(api)

	// 1. SFW broadcast must make 0 GetChannel calls!
	sfwItems := []CatalogItem{{
		SourceID: "booth", ExternalID: "sfw-1", Title: "Normal Outfit", Price: "¥ 500",
		URL: "https://booth.pm/ja/items/1", ThumbnailURL: "https://img.example/ok.png",
	}}
	if err := bc.Broadcast(ctx, &fakeSource{id: "booth"}, sfwItems); err != nil {
		t.Fatalf("SFW broadcast: %v", err)
	}
	if api.getChannelCalls.Load() != 0 {
		t.Fatalf("expected 0 GetChannel calls for SFW-only batch, got %d", api.getChannelCalls.Load())
	}

	// 2. Two more 403 broadcasts reach strike 3 -> purges g-403 while g-ok stays subscribed.
	for i := 0; i < 2; i++ {
		if err := bc.Broadcast(ctx, &fakeSource{id: "booth"}, sfwItems); err != nil {
			t.Fatalf("broadcast %d: %v", i, err)
		}
	}
	if sub403, _ := st.GetSubscription(ctx, "g-403"); sub403 != nil {
		t.Fatalf("expected g-403 purged after 3 consecutive 403 strikes, got %+v", sub403)
	}
	if subOK, _ := st.GetSubscription(ctx, "g-ok"); subOK == nil {
		t.Fatal("expected g-ok subscription preserved")
	}

	// 3. UpdateChannelNSFW updates cache directly so caution items render without GetChannel call.
	bc.UpdateChannelNSFW(101, true)
	cautionItems := []CatalogItem{{
		SourceID: "booth", ExternalID: "nsfw-1", Title: "【Ｒ１８】Item", Price: "¥ 500",
		URL: "https://booth.pm/ja/items/2", ThumbnailURL: "https://img.example/r18.png",
	}}
	if err := bc.Broadcast(ctx, &fakeSource{id: "booth"}, cautionItems); err != nil {
		t.Fatalf("caution broadcast: %v", err)
	}
	if api.getChannelCalls.Load() != 0 {
		t.Fatalf("expected UpdateChannelNSFW cache hit with 0 GetChannel calls, got %d", api.getChannelCalls.Load())
	}
	api.mu.Lock()
	msgs101 := api.sentMessages[101]
	api.mu.Unlock()
	lastMsg := msgs101[len(msgs101)-1]
	rawLast, _ := json.Marshal(lastMsg.Components)
	if !lastMsg.Flags.Has(discord.MessageFlagIsComponentsV2) || !containsString(string(rawLast), "https://img.example/r18.png") {
		t.Fatalf("expected thumbnail shown in V2 card for NSFW channel updated via GuildChannelUpdate, got %s", string(rawLast))
	}
}

func containsString(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func inspectV2MessageComponents(t *testing.T, comps []discord.LayoutComponent) (total int, maxOverflow int) {
	t.Helper()
	raw, err := json.Marshal(comps)
	if err != nil {
		t.Fatalf("marshal components: %v", err)
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal components: %v", err)
	}
	seenCustomIDs := make(map[string]struct{})
	var walk func(any)
	walk = func(node any) {
		switch v := node.(type) {
		case []any:
			for _, elem := range v {
				walk(elem)
			}
		case map[string]any:
			if cid, ok := v["custom_id"].(string); ok && cid != "" {
				if len(cid) > 100 {
					t.Fatalf("component custom_id exceeds 100 chars (%d): %q", len(cid), cid)
				}
				if _, dup := seenCustomIDs[cid]; dup {
					t.Fatalf("duplicate component custom_id %q in single V2 message", cid)
				}
				seenCustomIDs[cid] = struct{}{}
			}
			if tv, ok := v["type"].(float64); ok {
				total++
				if int(tv) == int(discord.ComponentTypeSection) && v["accessory"] == nil {
					t.Fatalf("Section missing accessory: %+v", v)
				}
				if int(tv) == int(discord.ComponentTypeOverflowMenu) {
					cnt := 0
					if groups, ok := v["groups"].([]any); ok {
						for _, g := range groups {
							if gm, ok := g.(map[string]any); ok {
								if gc, ok := gm["components"].([]any); ok {
									cnt += len(gc)
								}
							}
						}
					}
					if cnt > maxOverflow {
						maxOverflow = cnt
					}
				}
			}
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(root)
	return total, maxOverflow
}

func TestVRCItemsComponentsV2RichCardPolicies(t *testing.T) {
	src := &fakeSource{id: "booth"}
	zero := 0
	freeItem := CatalogItem{
		SourceID:     "booth",
		ExternalID:   "free-1",
		Title:        "無料シェーダー",
		Price:        "¥ 0",
		PriceJPY:     &zero,
		Category:     "3Dツール",
		Description:  "とても便利な無料シェーダーです。",
		ShopName:     "Free Lab",
		ShopURL:      "https://free-lab.booth.pm/",
		URL:          "https://booth.pm/ja/items/1",
		ThumbnailURL: "https://img.example/1.jpg",
		ImageURLs:    []string{"https://img.example/1.jpg", "https://img.example/2.jpg", "https://img.example/3.jpg"},
		Tags:         []string{"VRChat", "Shader", "無料", "改変", "Unity", "lilToon"},
		Variations: []ItemVariation{
			{Name: "通常版", Price: "¥ 0"},
			{Name: "応援版", Price: "¥ 500"},
		},
	}

	// SFW card has free accent color, full-width TextDisplay header, MediaGallery with thumbnail first, Collapsible, and OverflowMenu.
	freeContainer, cnt, _ := BuildItemCardContainer(src, freeItem, false, ImageModeSafe, nil)
	if freeContainer.AccentColor != accentColorFree {
		t.Fatalf("expected free accent color %#x, got %#x", accentColorFree, freeContainer.AccentColor)
	}
	rawFree, _ := json.Marshal(freeContainer)
	sFree := string(rawFree)
	for _, want := range []string{`"type":10`, `"type":12`, `"type":24`, `"type":25`, CustomIDCardOpenSetup} {
		if !containsString(sFree, want) {
			t.Fatalf("free V2 card missing %s: %s", want, sFree)
		}
	}
	for _, forbid := range []string{`"type":9`, `"type":11`} {
		if containsString(sFree, forbid) {
			t.Fatalf("free V2 card must not use top-right Section/Thumbnail (%s): %s", forbid, sFree)
		}
	}
	extractGalleryURLs := func(t *testing.T, raw []byte) []string {
		t.Helper()
		var parsed struct {
			Components []struct {
				Type  int `json:"type"`
				Items []struct {
					Media struct {
						URL string `json:"url"`
					} `json:"media"`
				} `json:"items"`
			} `json:"components"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshal card container: %v", err)
		}
		for _, c := range parsed.Components {
			if c.Type == int(discord.ComponentTypeMediaGallery) {
				urls := make([]string, 0, len(c.Items))
				for _, it := range c.Items {
					urls = append(urls, it.Media.URL)
				}
				return urls
			}
		}
		return nil
	}
	gotGallery := extractGalleryURLs(t, rawFree)
	wantGallery := []string{"https://img.example/1.jpg", "https://img.example/2.jpg", "https://img.example/3.jpg"}
	if len(gotGallery) != len(wantGallery) {
		t.Fatalf("expected gallery URLs %v, got %v", wantGallery, gotGallery)
	}
	for i := range wantGallery {
		if gotGallery[i] != wantGallery[i] {
			t.Fatalf("gallery URL[%d] mismatch: want %q, got %q (all=%v)", i, wantGallery[i], gotGallery[i], gotGallery)
		}
	}
	if cnt > maxV2ComponentsPerMessage {
		t.Fatalf("free card component count exceeds 40: %d", cnt)
	}

	// Single-image item also renders inside MediaGallery without Section/Thumbnail when ShopAvatarURL is empty.
	singleImgItem := freeItem
	singleImgItem.ImageURLs = nil
	singleImgItem.ThumbnailURL = "https://img.example/only.jpg"
	singleImgItem.ShopAvatarURL = ""
	singleContainer, _, _ := BuildItemCardContainer(src, singleImgItem, false, ImageModeSafe, nil)
	rawSingle, _ := json.Marshal(singleContainer)
	sSingle := string(rawSingle)
	if containsString(sSingle, `"type":9`) || containsString(sSingle, `"type":11`) {
		t.Fatalf("single-image card without ShopAvatarURL must not use top-right Section/Thumbnail: %s", sSingle)
	}
	gotSingle := extractGalleryURLs(t, rawSingle)
	if len(gotSingle) != 1 || gotSingle[0] != "https://img.example/only.jpg" {
		t.Fatalf("expected single-image gallery [https://img.example/only.jpg], got %v", gotSingle)
	}

	// Item WITH ShopAvatarURL renders Section + Small Thumbnail with shop icon while keeping ALL product images in MediaGallery.
	shopIconItem := freeItem
	shopIconItem.ShopAvatarURL = "https://img.example/shop-avatar.png"
	shopContainer, shopCnt, _ := BuildItemCardContainer(src, shopIconItem, false, ImageModeSafe, nil)
	rawShop, _ := json.Marshal(shopContainer)
	sShop := string(rawShop)
	for _, want := range []string{`"type":9`, `"type":11`, `"type":12`, "https://img.example/shop-avatar.png"} {
		if !containsString(sShop, want) {
			t.Fatalf("card with ShopAvatarURL missing %s: %s", want, sShop)
		}
	}
	gotShopGallery := extractGalleryURLs(t, rawShop)
	if len(gotShopGallery) != len(wantGallery) || gotShopGallery[0] != wantGallery[0] {
		t.Fatalf("expected product gallery preserved with ShopAvatarURL: want %v got %v", wantGallery, gotShopGallery)
	}
	if shopCnt > maxV2ComponentsPerMessage {
		t.Fatalf("card with ShopAvatarURL exceeds 40 components: %d", shopCnt)
	}
	// Three full cards WITH ShopAvatarURL in one batch must stay strictly <= 40 components.
	threeMsgs := BuildItemV2Messages(src, []CatalogItem{shopIconItem, shopIconItem, shopIconItem}, false, ImageModeSafe, nil)
	if len(threeMsgs) != 1 {
		t.Fatalf("expected 3 full cards with ShopAvatarURL packed into 1 message, got %d", len(threeMsgs))
	}
	if total, overflow := inspectV2MessageComponents(t, threeMsgs[0].Components); total > 40 || overflow > 8 {
		t.Fatalf("3 cards with ShopAvatarURL exceed V2 limits: total=%d overflow=%d", total, overflow)
	}

	// Sale item uses sale accent color.
	saleItem := freeItem
	saleItem.PriceJPY = nil
	saleItem.Price = "¥ 1,000"
	saleItem.IsOnSale = true
	saleContainer, _, _ := BuildItemCardContainer(src, saleItem, false, ImageModeSafe, nil)
	if saleContainer.AccentColor != accentColorSale {
		t.Fatalf("expected sale accent color %#x, got %#x", accentColorSale, saleContainer.AccentColor)
	}

	// NSFW caution item in non-NSFW safe mode suppresses Section/Thumbnail/MediaGallery including ShopAvatarURL.
	cautionItem := shopIconItem
	cautionItem.IsAdult = true
	cautionSafeMsgs := BuildItemV2Messages(src, []CatalogItem{cautionItem}, false, ImageModeSafe, nil)
	rawCautionSafe, _ := json.Marshal(cautionSafeMsgs[0].Components)
	sc := string(rawCautionSafe)
	if containsString(sc, `"type":9`) || containsString(sc, `"type":11`) || containsString(sc, `"type":12`) || containsString(sc, "https://img.example/") {
		t.Fatalf("expected NSFW caution images and shop avatar suppressed in non-NSFW safe mode, got %s", sc)
	}

	// text_only mode suppresses all images including ShopAvatarURL even for SFW items.
	textOnlyMsgs := BuildItemV2Messages(src, []CatalogItem{shopIconItem}, true, ImageModeTextOnly, nil)
	rawTextOnly, _ := json.Marshal(textOnlyMsgs[0].Components)
	stOnly := string(rawTextOnly)
	if containsString(stOnly, `"type":9`) || containsString(stOnly, `"type":11`) || containsString(stOnly, `"type":12`) || containsString(stOnly, "shop-avatar.png") {
		t.Fatalf("expected images and shop avatar suppressed in text_only mode, got %s", stOnly)
	}
	if total, overflow := inspectV2MessageComponents(t, textOnlyMsgs[0].Components); total > 40 || overflow > 8 {
		t.Fatalf("text_only exceeds limits: total=%d overflow=%d", total, overflow)
	}
	if !textOnlyMsgs[0].Flags.Has(discord.MessageFlagSuppressNotifications) {
		t.Fatal("expected MessageFlagSuppressNotifications set")
	}

	// Setup card must also be Components V2.
	setupMsg := BuildSetupCardMessage()
	if !setupMsg.Flags.Has(discord.MessageFlagIsComponentsV2) || setupMsg.Content != "" || len(setupMsg.Embeds) != 0 {
		t.Fatalf("setup card must be pure Components V2: flags=%v content=%q embeds=%d", setupMsg.Flags, setupMsg.Content, len(setupMsg.Embeds))
	}
	if total, overflow := inspectV2MessageComponents(t, setupMsg.Components); total > 40 || overflow > 8 {
		t.Fatalf("setup card exceeds limits: total=%d overflow=%d", total, overflow)
	}
}

func TestBuildItemV2MessagesUniqueCustomIDsAcrossMultiCardBatch(t *testing.T) {
	// Unit-test matcher helper.
	for _, wantTrue := range []string{
		CustomIDCardOpenSetup,
		"vrcitems:card_open_setup:0",
		"vrcitems:card_open_setup:12",
	} {
		if !IsCardOpenSetupCustomID(wantTrue) {
			t.Fatalf("expected IsCardOpenSetupCustomID(%q) == true", wantTrue)
		}
	}
	for _, wantFalse := range []string{
		"",
		"vrcitems:card_open_setup_other",
		"vrcitems:setup_channel",
	} {
		if IsCardOpenSetupCustomID(wantFalse) {
			t.Fatalf("expected IsCardOpenSetupCustomID(%q) == false", wantFalse)
		}
	}

	src := &fakeSource{id: "booth"}
	makeItems := func(n int) []CatalogItem {
		items := make([]CatalogItem, n)
		for i := 0; i < n; i++ {
			items[i] = CatalogItem{
				SourceID:     "booth",
				ExternalID:   fmt.Sprintf("item-%d", i+1),
				Title:        fmt.Sprintf("テスト衣装 %d", i+1),
				Price:        "¥ 1,500",
				Category:     "3D衣装",
				Description:  "テスト説明文です。",
				ShopName:     fmt.Sprintf("Shop %d", i+1),
				ShopURL:      fmt.Sprintf("https://shop-%d.booth.pm/", i+1),
				URL:          fmt.Sprintf("https://booth.pm/ja/items/%d", i+1),
				ThumbnailURL: fmt.Sprintf("https://img.example/%d-1.jpg", i+1),
				ImageURLs: []string{
					fmt.Sprintf("https://img.example/%d-1.jpg", i+1),
					fmt.Sprintf("https://img.example/%d-2.jpg", i+1),
				},
				Tags: []string{"VRChat", "衣装", "Unity"},
				Variations: []ItemVariation{
					{Name: "通常版", Price: "¥ 1,500"},
					{Name: "フルセット", Price: "¥ 2,500"},
				},
			}
		}
		return items
	}

	collectCustomIDs := func(t *testing.T, comps []discord.LayoutComponent) []string {
		t.Helper()
		raw, err := json.Marshal(comps)
		if err != nil {
			t.Fatalf("marshal components: %v", err)
		}
		var root any
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatalf("unmarshal components: %v", err)
		}
		var ids []string
		var walk func(any)
		walk = func(node any) {
			switch v := node.(type) {
			case []any:
				for _, elem := range v {
					walk(elem)
				}
			case map[string]any:
				if cid, ok := v["custom_id"].(string); ok && cid != "" {
					ids = append(ids, cid)
				}
				for _, child := range v {
					walk(child)
				}
			}
		}
		walk(root)
		return ids
	}

	for _, count := range []int{1, 2, 3, 8} {
		msgs := BuildItemV2Messages(src, makeItems(count), false, ImageModeSafe, nil)
		if len(msgs) == 0 {
			t.Fatalf("count=%d: expected at least one message", count)
		}
		sawMultiCardMsg := false
		for mi, msg := range msgs {
			if !msg.Flags.Has(discord.MessageFlagIsComponentsV2) {
				t.Fatalf("count=%d msg=%d: missing MessageFlagIsComponentsV2", count, mi)
			}
			if !msg.Flags.Has(discord.MessageFlagSuppressNotifications) {
				t.Fatalf("count=%d msg=%d: missing MessageFlagSuppressNotifications", count, mi)
			}
			total, overflow := inspectV2MessageComponents(t, msg.Components)
			if total > maxV2ComponentsPerMessage || overflow > 8 {
				t.Fatalf("count=%d msg=%d: exceeds V2 limits (total=%d overflow=%d)", count, mi, total, overflow)
			}
			if len(msg.Components) >= 3 {
				sawMultiCardMsg = true
			}
			ids := collectCustomIDs(t, msg.Components)
			if len(ids) == 0 {
				t.Fatalf("count=%d msg=%d: expected setup action custom_id in card overflow menu", count, mi)
			}
			for _, cid := range ids {
				if !IsCardOpenSetupCustomID(cid) {
					t.Fatalf("count=%d msg=%d: unexpected custom_id %q", count, mi, cid)
				}
			}
		}
		if (count == 3 || count == 8) && !sawMultiCardMsg {
			t.Fatalf("count=%d: expected at least one message packing multiple cards", count)
		}
	}
}

func TestPollerShutdownAbortsUnsentBatchesAndCommitsSentPrefix(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.MarkKnownItems(ctx, "booth", []string{"seed"}, time.Now().UTC()); err != nil {
		t.Fatalf("seed known: %v", err)
	}

	// 15 new items -> 2 batches (10 + 5). Trigger Shutdown after batch 1 completes.
	items := make([]CatalogItem, 0, 16)
	for i := 15; i >= 1; i-- {
		items = append(items, CatalogItem{
			SourceID:   "booth",
			ExternalID: fmt.Sprintf("item-%02d", i),
			Title:      fmt.Sprintf("Item %02d", i),
			Price:      "¥ 100",
			URL:        fmt.Sprintf("https://booth.pm/ja/items/%d", i),
		})
	}
	items = append(items, CatalogItem{
		SourceID: "booth", ExternalID: "seed", Title: "Seed", Price: "¥ 0", URL: "https://booth.pm/ja/items/0",
	})

	batch1Done := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	var batchCalls atomic.Int32
	poller, err := NewPoller(ctx, &fakeSource{id: "booth", pages: map[int]FetchPageResult{1: {Items: items}}}, st, nil, nil,
		WithJitterFunc(func() time.Duration { return 0 }),
		WithBroadcastTimeout(5*time.Second),
		WithBroadcaster(func(_ context.Context, _ ItemSource, batch []CatalogItem) error {
			n := batchCalls.Add(1)
			if n == 1 {
				close(batch1Done)
				<-releaseBatch1
			}
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	pollErrCh := make(chan error, 1)
	go func() {
		_, _, pErr := poller.PollOnce(context.Background())
		pollErrCh <- pErr
	}()

	<-batch1Done
	shutdownDone := make(chan struct{})
	go func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		poller.Shutdown(sCtx)
		close(shutdownDone)
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseBatch1)

	<-shutdownDone
	<-pollErrCh
	if got := batchCalls.Load(); got != 1 {
		t.Fatalf("expected unsent batch 2 skipped on Shutdown, got %d batch calls", got)
	}

	// Only seed + first 10 delivered items (oldest-to-newest: item-01..item-10) should be committed before Close.
	knownIDs, err := st.LoadRecentKnownIDs(ctx, "booth", 50)
	if err != nil {
		t.Fatalf("LoadRecentKnownIDs: %v", err)
	}
	if len(knownIDs) != 11 {
		t.Fatalf("expected 11 known IDs (seed + 10 delivered), got %d: %v", len(knownIDs), knownIDs)
	}
	if err := st.Close(ctx); err != nil {
		t.Fatalf("st.Close after poller.Shutdown: %v", err)
	}
}

func TestNSFWNormalizationObfuscationAndCorruptSubscriptionFailClosed(t *testing.T) {
	obfuscated := []string{
		"R\u200b18 差分",
		"R・1・8 モデル",
		"1 8 禁パック",
		"Ｒ．１８",
		"n.s.f.w",
		"¹⁸禁衣装",
	}
	for _, title := range obfuscated {
		if !IsNSFWWarning(CatalogItem{Title: title}) {
			t.Fatalf("expected obfuscated NSFW title to trigger caution: %q", title)
		}
	}
	if IsNSFWWarning(CatalogItem{Title: "裸足サンダル & 裸眼モデル"}) {
		t.Fatal("did not expect 裸足 / 裸眼 to trigger caution")
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	if _, err := st.BotsWriter().ExecContext(ctx,
		`INSERT INTO vrcitems_subscriptions (guild_id, channel_id, sources_json, image_mode, created_at, updated_at)
		 VALUES ('g-corrupt', '101', '{not-json', 'safe', 1, 1);`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSubscription(ctx, store.Subscription{
		GuildID: "g-valid", ChannelID: "102", Sources: []string{}, ImageMode: ImageModeSafe,
	}); err != nil {
		t.Fatal(err)
	}

	api := newFakeDiscordAPI()
	bc := NewBroadcaster(st, nil, WithBroadcastRate(1000))
	bc.SetClient(api)
	err = bc.Broadcast(ctx, &fakeSource{id: "booth"}, []CatalogItem{{
		SourceID: "booth", ExternalID: "1", Title: "Item", Price: "¥ 100", URL: "https://booth.pm/ja/items/1",
	}})
	if err != nil {
		t.Fatalf("Broadcast: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.sentMessages[101]) != 0 {
		t.Fatalf("expected corrupt subscription g-corrupt to fail closed (0 messages), got %d", len(api.sentMessages[101]))
	}
	if len(api.sentMessages[102]) != 1 {
		t.Fatalf("expected valid empty-sources subscription g-valid to receive 1 message, got %d", len(api.sentMessages[102]))
	}
}

func TestSafetyFilterCachesBlocklistAndInvalidates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	sf := NewSafetyFilter(st, nil, nil)
	items := []CatalogItem{{SourceID: "booth", ExternalID: "123", ShopID: "shopA", Title: "Test"}}

	// Warm cache (empty blocklist).
	out, err := sf.FilterItems(ctx, items)
	if err != nil || len(out) != 1 {
		t.Fatalf("initial filter: len=%d err=%v", len(out), err)
	}

	// Add blocklist rule in DB WITHOUT invalidating -> cached filter still returns item.
	if err := st.AddBlocklistEntry(ctx, store.BlocklistEntry{Kind: "item", SourceID: "booth", TargetID: "123"}); err != nil {
		t.Fatal(err)
	}
	outCached, err := sf.FilterItems(ctx, items)
	if err != nil || len(outCached) != 1 {
		t.Fatalf("expected cached filter to stay warm before Invalidate, got len=%d err=%v", len(outCached), err)
	}

	// After Invalidate -> reloads and blocks item.
	sf.Invalidate()
	outBlocked, err := sf.FilterItems(ctx, items)
	if err != nil || len(outBlocked) != 0 {
		t.Fatalf("expected item blocked after Invalidate, got len=%d err=%v", len(outBlocked), err)
	}

	// Remove rule + Invalidate -> item allowed again.
	if _, err := st.RemoveBlocklistEntry(ctx, "item", "booth", "123"); err != nil {
		t.Fatal(err)
	}
	sf.Invalidate()
	outUnblocked, err := sf.FilterItems(ctx, items)
	if err != nil || len(outUnblocked) != 1 {
		t.Fatalf("expected item unblocked after removal + Invalidate, got len=%d err=%v", len(outUnblocked), err)
	}
}

type enrichableFakeSource struct {
	fakeSource
	enrichFn func(context.Context, CatalogItem) (CatalogItem, error)
}

func (e *enrichableFakeSource) EnrichItem(ctx context.Context, item CatalogItem) (CatalogItem, error) {
	return e.enrichFn(ctx, item)
}

func TestSafetyFilterConcurrentInvalidateAndFilterNeverBypassesBlocklist(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	if err := st.AddBlocklistEntry(ctx, store.BlocklistEntry{Kind: "shop", SourceID: "booth", TargetID: "blocked-shop"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddBlocklistEntry(ctx, store.BlocklistEntry{Kind: "item", SourceID: "booth", TargetID: "blocked-item"}); err != nil {
		t.Fatal(err)
	}

	sf := NewSafetyFilter(st, nil, nil)
	items := []CatalogItem{
		{SourceID: "booth", ExternalID: "blocked-item", ShopID: "safe-shop", Title: "Blocked Item"},
		{SourceID: "booth", ExternalID: "ok-2", ShopID: "blocked-shop", Title: "Blocked Shop Item"},
		{SourceID: "booth", ExternalID: "ok-1", ShopID: "safe-shop", Title: "Allowed Item"},
	}

	// Warm initial snapshot before concurrent invalidations.
	if out, err := sf.FilterItems(ctx, items); err != nil || len(out) != 1 || out[0].ExternalID != "ok-1" {
		t.Fatalf("warm filter unexpected: out=%+v err=%v", out, err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	stop := make(chan struct{})

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				sf.Invalidate()
			}
		}
	})

	for range 4 {
		wg.Go(func() {
			for range 40 {
				out, err := sf.FilterItems(ctx, items)
				if err != nil {
					errCh <- err
					return
				}
				if len(out) != 1 || out[0].ExternalID != "ok-1" {
					errCh <- fmt.Errorf("blocklist bypassed under concurrent Invalidate: got %+v", out)
					return
				}
			}
		})
	}

	time.Sleep(15 * time.Millisecond)
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestPollerPartialBroadcastCommitsPrefixAndReFiltersAfterEnrich(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	if err := st.MarkKnownItems(ctx, "booth", []string{"seed"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := st.AddBlocklistEntry(ctx, store.BlocklistEntry{Kind: "shop", SourceID: "booth", TargetID: "evil-shop"}); err != nil {
		t.Fatal(err)
	}
	sf := NewSafetyFilter(st, nil, nil)

	// 12 allowed items + 1 item whose ShopID is empty initially and becomes "evil-shop" on EnrichItem.
	items := make([]CatalogItem, 0, 14)
	for i := 12; i >= 1; i-- {
		items = append(items, CatalogItem{
			SourceID:   "booth",
			ExternalID: fmt.Sprintf("item-%02d", i),
			Title:      fmt.Sprintf("Item %02d", i),
			Price:      "¥ 100",
			URL:        fmt.Sprintf("https://booth.pm/ja/items/%d", i),
		})
	}
	items = append(items,
		CatalogItem{SourceID: "booth", ExternalID: "hidden-blocked", Title: "Hidden", Price: "¥ 100", URL: "https://booth.pm/ja/items/999"},
		CatalogItem{SourceID: "booth", ExternalID: "seed", Title: "Seed", Price: "¥ 0", URL: "https://booth.pm/ja/items/0"},
	)

	src := &enrichableFakeSource{
		fakeSource: fakeSource{id: "booth", pages: map[int]FetchPageResult{1: {Items: items}}},
		enrichFn: func(_ context.Context, it CatalogItem) (CatalogItem, error) {
			if it.ExternalID == "hidden-blocked" {
				it.ShopID = "evil-shop"
			}
			return it, nil
		},
	}

	var mu sync.Mutex
	var deliveredBatches [][]string
	failSecond := true
	poller, err := NewPoller(ctx, src, st, sf, nil,
		WithJitterFunc(func() time.Duration { return 0 }),
		WithBroadcastTimeout(5*time.Second),
		WithBroadcaster(func(_ context.Context, _ ItemSource, batch []CatalogItem) error {
			ids := make([]string, len(batch))
			for i, it := range batch {
				if it.ExternalID == "hidden-blocked" {
					return fmt.Errorf("enriched blocked shop leaked into broadcast")
				}
				ids[i] = it.ExternalID
			}
			mu.Lock()
			callNum := len(deliveredBatches) + 1
			deliveredBatches = append(deliveredBatches, ids)
			mu.Unlock()
			if callNum == 2 && failSecond {
				failSecond = false
				return errors.New("transient batch 2 error")
			}
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: batch 1 (10 items) succeeds, batch 2 (2 items) fails -> prefix must be committed.
	if _, _, err := poller.PollOnce(ctx); err == nil {
		t.Fatal("expected batch 2 broadcast error on poll 1")
	}
	// Poll 2: must NOT resend batch 1; should retry only the remaining 2 items (item-11, item-12).
	if _, _, err := poller.PollOnce(ctx); err != nil {
		t.Fatalf("unexpected error on poll 2: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(deliveredBatches) != 3 {
		t.Fatalf("expected 3 broadcast calls (poll1-b1, poll1-b2-fail, poll2-retry), got %d: %+v", len(deliveredBatches), deliveredBatches)
	}
	if len(deliveredBatches[0]) != 10 {
		t.Fatalf("expected poll1 batch1 len=10 (hidden-blocked filtered after enrich), got %+v", deliveredBatches[0])
	}
	if len(deliveredBatches[2]) != 2 || deliveredBatches[2][0] != "item-11" || deliveredBatches[2][1] != "item-12" {
		t.Fatalf("expected poll2 to retry only [item-11 item-12], got %+v", deliveredBatches[2])
	}
}

func TestBroadcasterUpdateChannelNSFWIgnoresUnsubscribedAndClampsMetadata(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g-sub", ChannelID: "101", Sources: []string{"booth"}, ImageMode: ImageModeSafe})
	api := newFakeDiscordAPI()
	bc := NewBroadcaster(st, nil, WithBroadcastRate(1000))
	bc.SetClient(api)

	// Run one broadcast to sync subscribedChans.
	if err := bc.Broadcast(ctx, &fakeSource{id: "booth"}, []CatalogItem{{
		SourceID: "booth", ExternalID: "1", Title: "SFW", Price: "¥ 100", URL: "https://booth.pm/ja/items/1",
	}}); err != nil {
		t.Fatal(err)
	}

	bc.UpdateChannelNSFW(101, true)
	bc.UpdateChannelNSFW(999, true) // unsubscribed channel must be ignored

	bc.nsfwMu.RLock()
	_, hasSub := bc.nsfwCache["101"]
	_, hasUnsub := bc.nsfwCache["999"]
	bc.nsfwMu.RUnlock()
	if !hasSub {
		t.Fatal("expected subscribed channel 101 cached by UpdateChannelNSFW")
	}
	if hasUnsub {
		t.Fatal("expected unsubscribed channel 999 ignored by UpdateChannelNSFW")
	}

	longPrice := strings.Repeat("9", 60)
	longShop := strings.Repeat("S", 120)
	longURL := "https://booth.pm/ja/items/" + strings.Repeat("1", 520)
	c, _, _ := BuildItemCardContainer(&fakeSource{id: "booth"}, CatalogItem{
		SourceID:   "booth",
		ExternalID: "clamp-1",
		Title:      "Clamp Item",
		Price:      longPrice,
		ShopName:   longShop,
		URL:        longURL,
		ShopURL:    longURL,
	}, false, ImageModeSafe, nil)
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, longPrice) {
		t.Fatal("expected Price >40 runes to be clamped")
	}
	if strings.Contains(s, longShop) {
		t.Fatal("expected ShopName >80 runes to be clamped")
	}
	if strings.Contains(s, longURL) {
		t.Fatal("expected >512-char URL and ShopURL to be omitted")
	}
}

type hookedOnboardingRest struct {
	getAccessTokenFn func(snowflake.ID, string, string, string, ...rest.RequestOpt) (*discord.AccessTokenResponse, error)
	getCurrentUserFn func(string, ...rest.RequestOpt) (*discord.OAuth2User, error)
	getGuildFn       func(snowflake.ID, bool, ...rest.RequestOpt) (*discord.RestGuild, error)
	getMemberFn      func(snowflake.ID, snowflake.ID, ...rest.RequestOpt) (*discord.Member, error)
	createDMFn       func(snowflake.ID, ...rest.RequestOpt) (*discord.DMChannel, error)
	getChannelFn     func(snowflake.ID, ...rest.RequestOpt) (discord.Channel, error)
	getGuildChannels func(snowflake.ID, ...rest.RequestOpt) ([]discord.GuildChannel, error)
	createMessageFn  func(snowflake.ID, discord.MessageCreate, ...rest.RequestOpt) (*discord.Message, error)
}

func (h *hookedOnboardingRest) GetAccessToken(clientID snowflake.ID, clientSecret, code, redirectURI string, opts ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
	return h.getAccessTokenFn(clientID, clientSecret, code, redirectURI, opts...)
}

func (h *hookedOnboardingRest) GetCurrentUser(bearerToken string, opts ...rest.RequestOpt) (*discord.OAuth2User, error) {
	return h.getCurrentUserFn(bearerToken, opts...)
}

func (h *hookedOnboardingRest) GetGuild(guildID snowflake.ID, withCounts bool, opts ...rest.RequestOpt) (*discord.RestGuild, error) {
	return h.getGuildFn(guildID, withCounts, opts...)
}

func (h *hookedOnboardingRest) GetMember(guildID, userID snowflake.ID, opts ...rest.RequestOpt) (*discord.Member, error) {
	return h.getMemberFn(guildID, userID, opts...)
}

func (h *hookedOnboardingRest) CreateDMChannel(userID snowflake.ID, opts ...rest.RequestOpt) (*discord.DMChannel, error) {
	return h.createDMFn(userID, opts...)
}

func (h *hookedOnboardingRest) GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error) {
	return h.getChannelFn(channelID, opts...)
}

func (h *hookedOnboardingRest) GetGuildChannels(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.GuildChannel, error) {
	return h.getGuildChannels(guildID, opts...)
}

func (h *hookedOnboardingRest) CreateMessage(channelID snowflake.ID, msg discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error) {
	return h.createMessageFn(channelID, msg, opts...)
}

func TestOnboardingOAuthCallbackParallelizesDiscordLookups(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	userStarted := make(chan struct{})
	guildStarted := make(chan struct{})
	channelsStarted := make(chan struct{})
	var dmSent atomic.Bool

	rc := &hookedOnboardingRest{
		getAccessTokenFn: func(snowflake.ID, string, string, string, ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
			return &discord.AccessTokenResponse{AccessToken: "at"}, nil
		},
		getCurrentUserFn: func(string, ...rest.RequestOpt) (*discord.OAuth2User, error) {
			close(userStarted)
			select {
			case <-guildStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("GetCurrentUser did not overlap with GetGuild")
			}
			select {
			case <-channelsStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("GetCurrentUser did not overlap with GetGuildChannels")
			}
			return &discord.OAuth2User{User: discord.User{ID: 4242}}, nil
		},
		getGuildFn: func(guildID snowflake.ID, _ bool, _ ...rest.RequestOpt) (*discord.RestGuild, error) {
			close(guildStarted)
			select {
			case <-userStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("GetGuild did not overlap with GetCurrentUser")
			}
			return &discord.RestGuild{Guild: discord.Guild{ID: guildID, Name: "Parallel Guild", OwnerID: 4242}}, nil
		},
		getMemberFn: func(snowflake.ID, snowflake.ID, ...rest.RequestOpt) (*discord.Member, error) {
			return nil, errors.New("unexpected GetMember call for guild owner")
		},
		getGuildChannels: func(snowflake.ID, ...rest.RequestOpt) ([]discord.GuildChannel, error) {
			close(channelsStarted)
			select {
			case <-userStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("GetGuildChannels did not overlap with GetCurrentUser")
			}
			return []discord.GuildChannel{makeTextChannel(555, 777, false)}, nil
		},
		createDMFn: func(snowflake.ID, ...rest.RequestOpt) (*discord.DMChannel, error) {
			var dm discord.DMChannel
			_ = json.Unmarshal([]byte(`{"id":"9001","type":1}`), &dm)
			return &dm, nil
		},
		createMessageFn: func(snowflake.ID, discord.MessageCreate, ...rest.RequestOpt) (*discord.Message, error) {
			dmSent.Store(true)
			return &discord.Message{}, nil
		},
	}

	mgr := NewOnboardingManager(st, 999, "secret", "https://bot.example/oauth/vrc-items/callback", "hmac-secret", nil)
	defer mgr.Shutdown()
	mgr.SetRestClient(rc)

	res, err := mgr.HandleOAuthCallback(ctx, "auth-code-parallel", 777)
	if err != nil {
		t.Fatalf("HandleOAuthCallback failed: %v", err)
	}
	if !res.DMDelivered || res.DMChannelID != 9001 || !dmSent.Load() {
		t.Fatalf("expected DM delivered synchronously after parallel lookups, got res=%+v dmSent=%v", res, dmSent.Load())
	}
}

func TestOnboardingShutdownCancelsStuckAsyncTaskAndRejectsNewTasks(t *testing.T) {
	mgr := NewOnboardingManager(nil, 999, "secret", "https://bot.example/oauth/vrc-items/callback", "hmac-secret", nil)
	mgr.shutdownDrainTimeout = 40 * time.Millisecond

	started := make(chan struct{})
	finished := make(chan struct{})
	var cancelled, ranAfterShutdown atomic.Bool

	mgr.runAsync("stuck-task", func(taskCtx context.Context) {
		close(started)
		<-taskCtx.Done()
		cancelled.Store(true)
		close(finished)
	})

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck task did not start")
	}

	shutdownDone := make(chan struct{})
	go func() {
		mgr.Shutdown()
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown hung instead of cancelling stuck async task")
	}
	if !cancelled.Load() {
		t.Fatal("expected stuck task context to be cancelled by Shutdown")
	}
	select {
	case <-finished:
	default:
		t.Fatal("expected stuck task goroutine to finish before Shutdown returned")
	}

	mgr.runAsync("after-shutdown", func(context.Context) {
		ranAfterShutdown.Store(true)
	})
	shutdownAgain := make(chan struct{})
	go func() {
		mgr.Shutdown()
		close(shutdownAgain)
	}()
	select {
	case <-shutdownAgain:
	case <-time.After(2 * time.Second):
		t.Fatal("second Shutdown call did not return promptly")
	}
	if ranAfterShutdown.Load() {
		t.Fatal("expected async task submitted after Shutdown to be rejected")
	}
}

func makeDenseJapaneseBOOTHItem(idx int) CatalogItem {
	// Realistic ~115-byte BOOTH pximg URLs.
	imgs := make([]string, 0, 10)
	imgCount := 8 + (idx % 3) // 8, 9, or 10 images
	for j := 0; j < imgCount; j++ {
		imgs = append(imgs, fmt.Sprintf(
			"https://booth.pximg.net/c/620x620/01234567-89ab-cdef-0123-%012d/i/%07d/%08d-abcd-ef01-2345-6789abcdef01_base_resized.jpg",
			idx, 7000000+idx, 10000000+j,
		))
	}
	vars := make([]ItemVariation, 0, 8)
	for v := 0; v < 8; v++ {
		vars = append(vars, ItemVariation{
			Name:  fmt.Sprintf("カラーバリエーション第%d弾モデル", v+1),
			Price: fmt.Sprintf("¥ %d", 500+v*300),
		})
	}
	tags := []string{
		"VRChat", "3D衣装", "アバター対応", "lilToon", "ModularAvatar",
		"PB設定済み", "改変向け", "フルセット", "衣装セット", "テクスチャ付き",
		"UnityPackage", "Blender", "オリジナル", "新作衣装", "おすすめ",
	}
	return CatalogItem{
		SourceID:      "booth",
		ExternalID:    fmt.Sprintf("dense-%d", idx),
		Title:         fmt.Sprintf("【新着%d】サイバーストリート風フルコーディネート衣装セット・複数アバター対応・高精細テクスチャ同梱", idx),
		Price:         "¥ 2,500",
		Category:      "3D衣装",
		Description:   strings.Repeat("これは長文の日本語商品説明テキストです。", 35), // >700 runes
		ShopName:      fmt.Sprintf("アトリエテストショップ第%d号店", idx),
		ShopURL:       fmt.Sprintf("https://atelier-test-%d.booth.pm/", idx),
		ShopAvatarURL: fmt.Sprintf("https://booth.pximg.net/users/000000%02d/icon_image/abcdef01-2345-6789-abcd-ef0123456789_base_resized.jpg", idx),
		URL:           fmt.Sprintf("https://booth.pm/ja/items/%d", 7000000+idx),
		ThumbnailURL:  imgs[0],
		ImageURLs:     imgs,
		Tags:          tags,
		Variations:    vars,
	}
}

func TestBuildItemV2MessagesSplitsDenseJapaneseBatchWithinByteBudget(t *testing.T) {
	src := &fakeSource{id: "booth"}
	for _, count := range []int{5, 8} {
		items := make([]CatalogItem, count)
		for i := 0; i < count; i++ {
			items[i] = makeDenseJapaneseBOOTHItem(i + 1)
		}

		batches := buildItemV2MessageBatches(src, items, false, ImageModeSafe, nil)
		msgs := BuildItemV2Messages(src, items, false, ImageModeSafe, nil)
		if len(msgs) != len(batches) {
			t.Fatalf("count=%d: BuildItemV2Messages len=%d != batches len=%d", count, len(msgs), len(batches))
		}
		naiveMinMsgs := (count + maxCardsPerV2Message - 1) / maxCardsPerV2Message
		if len(msgs) <= naiveMinMsgs {
			t.Fatalf("count=%d: expected byte-budget splitting into >%d messages, got %d", count, naiveMinMsgs, len(msgs))
		}

		var allJSON strings.Builder
		for mi, batch := range batches {
			msg := batch.message
			if !msg.Flags.Has(discord.MessageFlagIsComponentsV2) || !msg.Flags.Has(discord.MessageFlagSuppressNotifications) {
				t.Fatalf("count=%d msg=%d: missing V2 or suppress-notifications flag: %v", count, mi, msg.Flags)
			}
			if msg.Content != "" || len(msg.Embeds) != 0 {
				t.Fatalf("count=%d msg=%d: V2 message must not set Content or Embeds", count, mi)
			}
			total, overflow := inspectV2MessageComponents(t, msg.Components)
			if total > maxV2ComponentsPerMessage || overflow > 8 {
				t.Fatalf("count=%d msg=%d: exceeds V2 limits total=%d overflow=%d", count, mi, total, overflow)
			}

			estBytes := 0
			if count > 1 {
				estBytes = v2BatchHeaderReserveBytes
			}
			for _, it := range batch.items {
				_, _, _, cardBytes := buildFittedItemCardContainer(src, it, false, ImageModeSafe, nil, 0)
				estBytes += cardBytes
			}
			if estBytes > maxV2EstimatedBytesPerMessage {
				t.Fatalf("count=%d msg=%d: estimatedBytes=%d exceeds maxV2EstimatedBytesPerMessage=%d", count, mi, estBytes, maxV2EstimatedBytesPerMessage)
			}

			raw, err := json.Marshal(msg.Components)
			if err != nil {
				t.Fatalf("marshal msg components: %v", err)
			}
			allJSON.Write(raw)
		}

		combined := allJSON.String()
		for _, it := range items {
			if !strings.Contains(combined, it.URL) {
				t.Fatalf("count=%d: rendered messages missing item URL %q", count, it.URL)
			}
			if !strings.Contains(combined, fmt.Sprintf("【新着%s】", strings.TrimPrefix(it.ExternalID, "dense-"))) {
				t.Fatalf("count=%d: rendered messages missing item title prefix for %q", count, it.ExternalID)
			}
		}
	}
}

func TestBuildItemCardContainerDegradesExtremeSingleCardAndCompactRespectsSafety(t *testing.T) {
	src := &fakeSource{id: "booth"}
	longImgs := make([]string, 10)
	for i := range longImgs {
		longImgs[i] = fmt.Sprintf("https://booth.pximg.net/c/1000x1000/%02d/%s.jpg", i, strings.Repeat("a", 210))
	}
	extreme := CatalogItem{
		SourceID:      "booth",
		ExternalID:    "extreme-1",
		Title:         strings.Repeat("超長タイトル", 40),
		Price:         "¥ 99,999",
		Category:      "3Dモデル",
		Description:   strings.Repeat("とても長い説明文です。", 80),
		ShopName:      strings.Repeat("超長ショップ名", 20),
		ShopURL:       "https://extreme-shop.booth.pm/",
		ShopAvatarURL: "https://booth.pximg.net/users/extreme/icon/" + strings.Repeat("b", 180) + ".jpg",
		URL:           "https://booth.pm/ja/items/9999999",
		ThumbnailURL:  longImgs[0],
		ImageURLs:     longImgs,
		Tags:          []string{"VRChat", "衣装", "Shader", "Unity", "Blender", "PB", "MA", "オリジナル"},
		Variations: []ItemVariation{
			{Name: strings.Repeat("通常版", 15), Price: "¥ 1,000"},
			{Name: strings.Repeat("豪華版", 15), Price: "¥ 5,000"},
		},
	}

	c, cnt, _, estBytes := buildFittedItemCardContainer(src, extreme, false, ImageModeSafe, nil, 0)
	if estBytes > maxV2SingleCardBytes {
		t.Fatalf("expected extreme single card degraded to <= %d bytes, got %d", maxV2SingleCardBytes, estBytes)
	}
	if cnt > maxV2ComponentsPerMessage {
		t.Fatalf("extreme card component count exceeds 40: %d", cnt)
	}
	wrapped := discord.NewMessageCreateV2(c).AddFlags(discord.MessageFlagSuppressNotifications)
	if total, overflow := inspectV2MessageComponents(t, wrapped.Components); total > maxV2ComponentsPerMessage || overflow > 8 {
		t.Fatalf("extreme card violates V2 limits: total=%d overflow=%d", total, overflow)
	}

	// BuildCompactItemV2Message must suppress all images in text_only mode.
	compactTextOnly := BuildCompactItemV2Message(src, extreme, true, ImageModeTextOnly, nil)
	if !compactTextOnly.Flags.Has(discord.MessageFlagIsComponentsV2) || !compactTextOnly.Flags.Has(discord.MessageFlagSuppressNotifications) {
		t.Fatalf("compact text_only missing required flags: %v", compactTextOnly.Flags)
	}
	if total, overflow := inspectV2MessageComponents(t, compactTextOnly.Components); total > maxV2ComponentsPerMessage || overflow > 8 {
		t.Fatalf("compact text_only violates V2 limits: total=%d overflow=%d", total, overflow)
	}
	rawTextOnly, _ := json.Marshal(compactTextOnly.Components)
	sTextOnly := string(rawTextOnly)
	if strings.Contains(sTextOnly, "booth.pximg.net") || strings.Contains(sTextOnly, `"type":9`) || strings.Contains(sTextOnly, `"type":11`) || strings.Contains(sTextOnly, `"type":12`) {
		t.Fatalf("compact text_only leaked images or Section/Thumbnail: %s", sTextOnly)
	}

	// BuildCompactItemV2Message must suppress all images for NSFW caution items in non-NSFW safe mode.
	nsfwItem := extreme
	nsfwItem.IsAdult = true
	compactNSFWSafe := BuildCompactItemV2Message(src, nsfwItem, false, ImageModeSafe, nil)
	if total, overflow := inspectV2MessageComponents(t, compactNSFWSafe.Components); total > maxV2ComponentsPerMessage || overflow > 8 {
		t.Fatalf("compact NSFW safe violates V2 limits: total=%d overflow=%d", total, overflow)
	}
	rawNSFWSafe, _ := json.Marshal(compactNSFWSafe.Components)
	sNSFWSafe := string(rawNSFWSafe)
	if strings.Contains(sNSFWSafe, "booth.pximg.net") || strings.Contains(sNSFWSafe, `"type":9`) || strings.Contains(sNSFWSafe, `"type":11`) || strings.Contains(sNSFWSafe, `"type":12`) {
		t.Fatalf("compact NSFW safe leaked images or Section/Thumbnail: %s", sNSFWSafe)
	}

	// Safe SFW compact card emits at most 1 image and no Section/Thumbnail or Collapsible.
	compactSFW := BuildCompactItemV2Message(src, extreme, false, ImageModeSafe, nil)
	if total, overflow := inspectV2MessageComponents(t, compactSFW.Components); total > maxV2ComponentsPerMessage || overflow > 8 {
		t.Fatalf("compact SFW violates V2 limits: total=%d overflow=%d", total, overflow)
	}
	rawSFW, _ := json.Marshal(compactSFW.Components)
	sSFW := string(rawSFW)
	if strings.Contains(sSFW, `"type":9`) || strings.Contains(sSFW, `"type":11`) || strings.Contains(sSFW, `"type":24`) {
		t.Fatalf("compact SFW must omit Section/Thumbnail/Collapsible: %s", sSFW)
	}
	if strings.Contains(sSFW, longImgs[1]) || !strings.Contains(sSFW, longImgs[0]) {
		t.Fatalf("compact SFW must include only the first image URL")
	}
}

type mock40005DiscordAPI struct {
	mu           sync.Mutex
	onCreate     func(channelID snowflake.ID, msg discord.MessageCreate) error
	delivered    []discord.MessageCreate
	allAttempted []discord.MessageCreate
}

func (m *mock40005DiscordAPI) CreateMessage(channelID snowflake.ID, msg discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allAttempted = append(m.allAttempted, msg)
	if m.onCreate != nil {
		if err := m.onCreate(channelID, msg); err != nil {
			return nil, err
		}
	}
	m.delivered = append(m.delivered, msg)
	return &discord.Message{}, nil
}

func (m *mock40005DiscordAPI) GetChannel(channelID snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	return makeTextChannel(channelID, 1, false), nil
}

func err40005() error {
	return &rest.Error{
		Response: &http.Response{StatusCode: http.StatusRequestEntityTooLarge},
		Code:     rest.JSONErrorCodeRequestEntityTooLarge,
		Message:  "Message size exceeds maximum allowed. Oversized fields: message.components=10410",
	}
}

func TestBroadcaster40005SplitsMultiCardAndFallsBackToCompactWithoutDroppingLaterMessages(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{id: "booth"}

	makeLightItems := func(n int) []CatalogItem {
		out := make([]CatalogItem, n)
		for i := 0; i < n; i++ {
			out[i] = CatalogItem{
				SourceID:     "booth",
				ExternalID:   fmt.Sprintf("item-%d", i+1),
				Title:        fmt.Sprintf("Item %d", i+1),
				Price:        "¥ 500",
				ShopName:     fmt.Sprintf("Shop %d", i+1),
				ShopURL:      fmt.Sprintf("https://shop-%d.booth.pm/", i+1),
				URL:          fmt.Sprintf("https://booth.pm/ja/items/%d", i+1),
				Description:  "テスト説明",
				ThumbnailURL: fmt.Sprintf("https://img.example/%d.jpg", i+1),
				Tags:         []string{"VRChat", "衣装", "Unity", "Shader", "PB", "MA"},
			}
		}
		return out
	}

	containsURL := func(msgs []discord.MessageCreate, targetURL string) bool {
		for _, msg := range msgs {
			raw, _ := json.Marshal(msg.Components)
			if strings.Contains(string(raw), targetURL) {
				return true
			}
		}
		return false
	}

	t.Run("multi-card 40005 splits batch and continues to later messages", func(t *testing.T) {
		st, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close(ctx)
		_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g1", ChannelID: "111", Sources: []string{"booth"}, ImageMode: ImageModeSafe})

		api := &mock40005DiscordAPI{
			onCreate: func(_ snowflake.ID, msg discord.MessageCreate) error {
				raw, _ := json.Marshal(msg.Components)
				// Reject the first 3-card batch (contains item 1, 2, 3 together).
				s := string(raw)
				if strings.Contains(s, "https://booth.pm/ja/items/1") && strings.Contains(s, "https://booth.pm/ja/items/2") {
					return err40005()
				}
				return nil
			},
		}
		bc := NewBroadcaster(st, nil, WithBroadcastRate(1000))
		bc.SetClient(api)

		items := makeLightItems(5) // packs as 3 + 2
		if err := bc.Broadcast(ctx, src, items); err != nil {
			t.Fatalf("Broadcast: %v", err)
		}

		// Expect 3 single-card retries + 1 remaining 2-card message = 4 delivered messages.
		if len(api.delivered) != 4 {
			t.Fatalf("expected 4 delivered messages (3 split singles + 1 batch of 2), got %d (attempted=%d)", len(api.delivered), len(api.allAttempted))
		}
		for _, it := range items {
			if !containsURL(api.delivered, it.URL) {
				t.Fatalf("missing delivered item URL %q", it.URL)
			}
		}
		if sub, err := st.GetSubscription(ctx, "g1"); err != nil || sub == nil {
			t.Fatalf("subscription must not be purged on 40005, got sub=%+v err=%v", sub, err)
		}
	})

	t.Run("single-card 40005 retries with compact fallback without dropping later messages", func(t *testing.T) {
		st, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close(ctx)
		_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g1", ChannelID: "111", Sources: []string{"booth"}, ImageMode: ImageModeSafe})

		api := &mock40005DiscordAPI{
			onCreate: func(_ snowflake.ID, msg discord.MessageCreate) error {
				raw, _ := json.Marshal(msg.Components)
				s := string(raw)
				// Reject full card for item 1 (has Collapsible type 24); accept compact card (no type 24).
				if strings.Contains(s, "https://booth.pm/ja/items/1") && strings.Contains(s, `"type":24`) {
					return err40005()
				}
				return nil
			},
		}
		bc := NewBroadcaster(st, nil, WithBroadcastRate(1000))
		bc.SetClient(api)

		items := makeLightItems(1)
		if err := bc.Broadcast(ctx, src, items); err != nil {
			t.Fatalf("Broadcast: %v", err)
		}
		if len(api.allAttempted) != 2 || len(api.delivered) != 1 {
			t.Fatalf("expected 1 failed full + 1 succeeded compact retry, got attempted=%d delivered=%d", len(api.allAttempted), len(api.delivered))
		}
		rawDelivered, _ := json.Marshal(api.delivered[0].Components)
		if strings.Contains(string(rawDelivered), `"type":24`) {
			t.Fatalf("expected compact fallback without Collapsible, got %s", string(rawDelivered))
		}
		if !containsURL(api.delivered, items[0].URL) {
			t.Fatalf("missing delivered compact item URL %q", items[0].URL)
		}
		if sub, err := st.GetSubscription(ctx, "g1"); err != nil || sub == nil {
			t.Fatalf("subscription must not be purged on 40005, got sub=%+v err=%v", sub, err)
		}
	})

	t.Run("compact fallback failure on one item still delivers remaining items in split batch", func(t *testing.T) {
		st, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close(ctx)
		_, _ = st.UpsertSubscription(ctx, store.Subscription{GuildID: "g1", ChannelID: "111", Sources: []string{"booth"}, ImageMode: ImageModeSafe})

		api := &mock40005DiscordAPI{
			onCreate: func(_ snowflake.ID, msg discord.MessageCreate) error {
				raw, _ := json.Marshal(msg.Components)
				// Reject anything containing item 1 (initial 3-card batch, single retry, and compact retry).
				if strings.Contains(string(raw), "https://booth.pm/ja/items/1") {
					return err40005()
				}
				return nil
			},
		}
		bc := NewBroadcaster(st, nil, WithBroadcastRate(1000))
		bc.SetClient(api)

		items := makeLightItems(5) // packs as 3 + 2
		if err := bc.Broadcast(ctx, src, items); err != nil {
			t.Fatalf("Broadcast: %v", err)
		}

		// Item 1 fails (batch + single + compact), items 2 & 3 succeed as singles, items 4 & 5 succeed as batch 2.
		if containsURL(api.delivered, items[0].URL) {
			t.Fatalf("item 1 should have failed in this scenario")
		}
		for _, it := range items[1:] {
			if !containsURL(api.delivered, it.URL) {
				t.Fatalf("expected item %q to still be delivered despite item 1 failing", it.URL)
			}
		}
		if len(api.delivered) != 3 {
			t.Fatalf("expected 3 delivered messages (item 2, item 3, batch 4+5), got %d", len(api.delivered))
		}
		if sub, err := st.GetSubscription(ctx, "g1"); err != nil || sub == nil {
			t.Fatalf("subscription must not be purged on 40005, got sub=%+v err=%v", sub, err)
		}
	})
}
