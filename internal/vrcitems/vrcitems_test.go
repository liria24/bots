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
	deletedWebhooks []string
	tokenResp       *discord.AccessTokenResponse
	failChannel404  map[snowflake.ID]bool
	failChannel403  map[snowflake.ID]bool
	getChannelCalls atomic.Int32
}

func newFakeDiscordAPI() *fakeDiscordAPI {
	return &fakeDiscordAPI{
		sentMessages:   make(map[snowflake.ID][]discord.MessageCreate),
		channels:       make(map[snowflake.ID]discord.Channel),
		guildChannels:  make(map[snowflake.ID][]discord.GuildChannel),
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
	return f.tokenResp, nil
}

func (f *fakeDiscordAPI) DeleteWebhookWithToken(webhookID snowflake.ID, webhookToken string, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	f.deletedWebhooks = append(f.deletedWebhooks, fmt.Sprintf("%s:%s", webhookID.String(), webhookToken))
	f.mu.Unlock()
	return nil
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

func TestOnboardingPathADeletesTempWebhookAndCancelsDebounce(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	api := newFakeDiscordAPI()
	api.channels[555] = makeTextChannel(555, 777, false)
	api.channels[666] = makeForumChannel(666, 777)
	api.guildChannels[777] = []discord.GuildChannel{makeTextChannel(555, 777, false)}

	var tok discord.AccessTokenResponse
	if err := json.Unmarshal([]byte(`{
		"access_token":"at",
		"token_type":"Bearer",
		"expires_in":3600,
		"refresh_token":"rt",
		"scope":"bot applications.commands webhook.incoming",
		"webhook":{"id":"888","token":"wh-tok","channel_id":"555","guild_id":"777"}
	}`), &tok); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}
	api.tokenResp = &tok

	mgr := NewOnboardingManager(st, 999, "secret", "https://bot.example/oauth/vrc-items/callback", "hmac-secret", nil,
		WithDebounceDelay(80*time.Millisecond),
	)
	defer mgr.Shutdown()
	mgr.SetRestClient(api)

	// Simulate GUILD_CREATE arriving before OAuth callback.
	ch555 := snowflake.ID(555)
	mgr.ScheduleGuildOnboarding(777, &ch555)

	res, err := mgr.HandleOAuthCallback(ctx, "auth-code-1")
	if err != nil {
		t.Fatalf("HandleOAuthCallback: %v", err)
	}
	if !res.TempWebhookCleanedUp {
		t.Fatal("expected temporary incoming webhook to be deleted immediately")
	}
	if len(api.deletedWebhooks) != 1 || api.deletedWebhooks[0] != "888:wh-tok" {
		t.Fatalf("expected webhook 888 deleted, got %+v", api.deletedWebhooks)
	}

	// Wait past Path B debounce window -> MUST NOT send duplicate setup card.
	time.Sleep(150 * time.Millisecond)
	api.mu.Lock()
	msgs := api.sentMessages[555]
	api.mu.Unlock()
	if len(msgs) != 1 {
		t.Fatalf("expected only 1 confirmation message (no duplicate setup card), got %d", len(msgs))
	}

	// Forum channel selected via OAuth must be rejected while still cleaning up temporary webhook.
	var forumTok discord.AccessTokenResponse
	_ = json.Unmarshal([]byte(`{
		"access_token":"at",
		"token_type":"Bearer",
		"expires_in":3600,
		"refresh_token":"rt",
		"scope":"bot applications.commands webhook.incoming",
		"webhook":{"id":"889","token":"wh-tok2","channel_id":"666","guild_id":"777"}
	}`), &forumTok)
	api.tokenResp = &forumTok
	if _, err := mgr.HandleOAuthCallback(ctx, "auth-code-2"); !errors.Is(err, ErrUnsupportedChannelType) {
		t.Fatalf("expected ErrUnsupportedChannelType for forum channel, got %v", err)
	}
	if len(api.deletedWebhooks) != 2 {
		t.Fatal("expected temporary webhook deleted even when channel type is rejected")
	}

	// Channel belonging to a different guild than OAuth webhook guild must be rejected.
	api.channels[556] = makeTextChannel(556, 8888, false)
	var mismatchTok discord.AccessTokenResponse
	_ = json.Unmarshal([]byte(`{
		"access_token":"at",
		"token_type":"Bearer",
		"expires_in":3600,
		"refresh_token":"rt",
		"scope":"bot applications.commands webhook.incoming",
		"webhook":{"id":"890","token":"wh-tok3","channel_id":"556","guild_id":"777"}
	}`), &mismatchTok)
	api.tokenResp = &mismatchTok
	if _, err := mgr.HandleOAuthCallback(ctx, "auth-code-3"); !errors.Is(err, ErrChannelGuildMismatch) {
		t.Fatalf("expected ErrChannelGuildMismatch, got %v", err)
	}

	// Re-setup via OAuth must preserve existing ImageMode and Sources!
	if _, err := st.UpsertSubscription(ctx, store.Subscription{
		GuildID:   "777",
		ChannelID: "555",
		Sources:   []string{"booth", "jinxxy"},
		ImageMode: ImageModeTextOnly,
	}); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	var resetupTok discord.AccessTokenResponse
	_ = json.Unmarshal([]byte(`{
		"access_token":"at",
		"token_type":"Bearer",
		"expires_in":3600,
		"refresh_token":"rt",
		"scope":"bot applications.commands webhook.incoming",
		"webhook":{"id":"891","token":"wh-tok4","channel_id":"555","guild_id":"777"}
	}`), &resetupTok)
	api.tokenResp = &resetupTok
	if _, err := mgr.HandleOAuthCallback(ctx, "auth-code-4"); err != nil {
		t.Fatalf("re-setup HandleOAuthCallback: %v", err)
	}
	subAfter, err := st.GetSubscription(ctx, "777")
	if err != nil || subAfter == nil {
		t.Fatalf("GetSubscription after re-setup: %v", err)
	}
	if subAfter.ImageMode != ImageModeTextOnly || len(subAfter.Sources) != 2 || subAfter.Sources[1] != "jinxxy" {
		t.Fatalf("expected existing ImageMode & Sources preserved, got %+v", subAfter)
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

	// Single-image item also renders inside MediaGallery without Section/Thumbnail.
	singleImgItem := freeItem
	singleImgItem.ImageURLs = nil
	singleImgItem.ThumbnailURL = "https://img.example/only.jpg"
	singleContainer, _, _ := BuildItemCardContainer(src, singleImgItem, false, ImageModeSafe, nil)
	rawSingle, _ := json.Marshal(singleContainer)
	sSingle := string(rawSingle)
	if containsString(sSingle, `"type":9`) || containsString(sSingle, `"type":11`) {
		t.Fatalf("single-image card must not use top-right Section/Thumbnail: %s", sSingle)
	}
	gotSingle := extractGalleryURLs(t, rawSingle)
	if len(gotSingle) != 1 || gotSingle[0] != "https://img.example/only.jpg" {
		t.Fatalf("expected single-image gallery [https://img.example/only.jpg], got %v", gotSingle)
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

	// NSFW caution item in non-NSFW safe mode suppresses Section/Thumbnail/MediaGallery.
	cautionItem := freeItem
	cautionItem.IsAdult = true
	cautionSafeMsgs := BuildItemV2Messages(src, []CatalogItem{cautionItem}, false, ImageModeSafe, nil)
	rawCautionSafe, _ := json.Marshal(cautionSafeMsgs[0].Components)
	sc := string(rawCautionSafe)
	if containsString(sc, `"type":9`) || containsString(sc, `"type":11`) || containsString(sc, `"type":12`) || containsString(sc, "https://img.example/") {
		t.Fatalf("expected NSFW caution images suppressed in non-NSFW safe mode, got %s", sc)
	}

	// text_only mode suppresses all images even for SFW items.
	textOnlyMsgs := BuildItemV2Messages(src, []CatalogItem{freeItem}, true, ImageModeTextOnly, nil)
	rawTextOnly, _ := json.Marshal(textOnlyMsgs[0].Components)
	stOnly := string(rawTextOnly)
	if containsString(stOnly, `"type":9`) || containsString(stOnly, `"type":11`) || containsString(stOnly, `"type":12`) {
		t.Fatalf("expected images suppressed in text_only mode, got %s", stOnly)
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
	deleteWebhookFn  func(snowflake.ID, string, ...rest.RequestOpt) error
	getChannelFn     func(snowflake.ID, ...rest.RequestOpt) (discord.Channel, error)
	getGuildChannels func(snowflake.ID, ...rest.RequestOpt) ([]discord.GuildChannel, error)
	createMessageFn  func(snowflake.ID, discord.MessageCreate, ...rest.RequestOpt) (*discord.Message, error)
}

func (h *hookedOnboardingRest) GetAccessToken(clientID snowflake.ID, clientSecret, code, redirectURI string, opts ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
	return h.getAccessTokenFn(clientID, clientSecret, code, redirectURI, opts...)
}

func (h *hookedOnboardingRest) DeleteWebhookWithToken(webhookID snowflake.ID, webhookToken string, opts ...rest.RequestOpt) error {
	return h.deleteWebhookFn(webhookID, webhookToken, opts...)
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

func TestOnboardingOAuthCallbackParallelizesAndDetachesNotifications(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var textTok discord.AccessTokenResponse
	if err := json.Unmarshal([]byte(`{
		"access_token":"at",
		"token_type":"Bearer",
		"expires_in":3600,
		"refresh_token":"rt",
		"scope":"bot applications.commands webhook.incoming",
		"webhook":{"id":"888","token":"wh-tok","channel_id":"555","guild_id":"777"}
	}`), &textTok); err != nil {
		t.Fatalf("unmarshal text token: %v", err)
	}

	deleteStarted := make(chan struct{})
	getChannelStarted := make(chan struct{})
	confirmStarted := make(chan struct{})
	releaseConfirm := make(chan struct{})
	var webhookDeleted, confirmDone atomic.Bool

	rc := &hookedOnboardingRest{
		getAccessTokenFn: func(snowflake.ID, string, string, string, ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
			return &textTok, nil
		},
		deleteWebhookFn: func(snowflake.ID, string, ...rest.RequestOpt) error {
			close(deleteStarted)
			select {
			case <-getChannelStarted:
			case <-time.After(2 * time.Second):
				return errors.New("DeleteWebhookWithToken did not overlap with GetChannel")
			}
			webhookDeleted.Store(true)
			return nil
		},
		getChannelFn: func(id snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
			close(getChannelStarted)
			select {
			case <-deleteStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("GetChannel did not overlap with DeleteWebhookWithToken")
			}
			return makeTextChannel(id, 777, false), nil
		},
		getGuildChannels: func(snowflake.ID, ...rest.RequestOpt) ([]discord.GuildChannel, error) {
			return nil, nil
		},
		createMessageFn: func(snowflake.ID, discord.MessageCreate, ...rest.RequestOpt) (*discord.Message, error) {
			close(confirmStarted)
			<-releaseConfirm
			confirmDone.Store(true)
			return &discord.Message{}, nil
		},
	}

	mgr := NewOnboardingManager(st, 999, "secret", "https://bot.example/oauth/vrc-items/callback", "hmac-secret", nil)
	mgr.SetRestClient(rc)

	reqCtx, reqCancel := context.WithCancel(ctx)
	res, err := mgr.HandleOAuthCallback(reqCtx, "auth-code-parallel")
	if err != nil {
		t.Fatalf("HandleOAuthCallback failed: %v", err)
	}
	if !res.TempWebhookCleanedUp || !webhookDeleted.Load() {
		t.Fatal("expected temporary webhook deleted before HandleOAuthCallback returned")
	}
	sub, err := st.GetSubscription(ctx, "777")
	if err != nil || sub == nil || sub.ChannelID != "555" {
		t.Fatalf("expected subscription persisted before HandleOAuthCallback returned, got sub=%+v err=%v", sub, err)
	}

	// Cancelling the request context immediately after callback return must not abort confirmation delivery.
	reqCancel()

	select {
	case <-confirmStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmation CreateMessage did not start")
	}
	if confirmDone.Load() {
		t.Fatal("confirmation CreateMessage finished before release")
	}

	shutdownDone := make(chan struct{})
	go func() {
		mgr.Shutdown()
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned before in-flight confirmation CreateMessage completed")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseConfirm)
	select {
	case <-shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown timed out waiting for confirmation CreateMessage")
	}
	if !confirmDone.Load() {
		t.Fatal("expected confirmation CreateMessage to complete before Shutdown returned")
	}

	// Unsupported channel (forum) must also delete the temp webhook before returning and detach fallback card delivery.
	var forumTok discord.AccessTokenResponse
	if err := json.Unmarshal([]byte(`{
		"access_token":"at",
		"token_type":"Bearer",
		"expires_in":3600,
		"refresh_token":"rt",
		"scope":"bot applications.commands webhook.incoming",
		"webhook":{"id":"889","token":"wh-tok2","channel_id":"666","guild_id":"777"}
	}`), &forumTok); err != nil {
		t.Fatalf("unmarshal forum token: %v", err)
	}

	fallbackStarted := make(chan struct{})
	releaseFallback := make(chan struct{})
	var forumWebhookDeleted, fallbackSent atomic.Bool

	rcForum := &hookedOnboardingRest{
		getAccessTokenFn: func(snowflake.ID, string, string, string, ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
			return &forumTok, nil
		},
		deleteWebhookFn: func(snowflake.ID, string, ...rest.RequestOpt) error {
			forumWebhookDeleted.Store(true)
			return nil
		},
		getChannelFn: func(id snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
			return makeForumChannel(id, 777), nil
		},
		getGuildChannels: func(snowflake.ID, ...rest.RequestOpt) ([]discord.GuildChannel, error) {
			close(fallbackStarted)
			<-releaseFallback
			return []discord.GuildChannel{makeTextChannel(555, 777, false)}, nil
		},
		createMessageFn: func(snowflake.ID, discord.MessageCreate, ...rest.RequestOpt) (*discord.Message, error) {
			fallbackSent.Store(true)
			return &discord.Message{}, nil
		},
	}

	mgr2 := NewOnboardingManager(st, 999, "secret", "https://bot.example/oauth/vrc-items/callback", "hmac-secret", nil)
	mgr2.SetRestClient(rcForum)

	forumRes, err := mgr2.HandleOAuthCallback(ctx, "auth-code-forum")
	if !errors.Is(err, ErrUnsupportedChannelType) {
		t.Fatalf("expected ErrUnsupportedChannelType, got %v", err)
	}
	if !forumRes.TempWebhookCleanedUp || !forumRes.ChannelRejected || !forumWebhookDeleted.Load() {
		t.Fatalf("expected temp webhook deleted and channel rejected, got res=%+v deleted=%v", forumRes, forumWebhookDeleted.Load())
	}

	select {
	case <-fallbackStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("fallback setup card task did not start")
	}
	if fallbackSent.Load() {
		t.Fatal("fallback setup card was sent before GetGuildChannels was released")
	}

	close(releaseFallback)
	mgr2.Shutdown()
	if !fallbackSent.Load() {
		t.Fatal("expected fallback setup card to complete before Shutdown returned")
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
