package liria

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/platform/store"
)

type recordedChannelMsg struct {
	ChannelID snowflake.ID
	Msg       discord.MessageCreate
}

type recordedWebhookMsg struct {
	WebhookID snowflake.ID
	Token     string
	Msg       discord.WebhookMessageCreate
}

type fakeDeliveryClient struct {
	mu          sync.Mutex
	channelMsgs []recordedChannelMsg
	webhookMsgs []recordedWebhookMsg
	dmUserToCh  map[snowflake.ID]snowflake.ID
	notifyCh    chan struct{}
}

func newFakeDeliveryClient() *fakeDeliveryClient {
	return &fakeDeliveryClient{
		dmUserToCh: map[snowflake.ID]snowflake.ID{100: 9900},
		notifyCh:   make(chan struct{}, 16),
	}
}

func (f *fakeDeliveryClient) CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	f.channelMsgs = append(f.channelMsgs, recordedChannelMsg{ChannelID: channelID, Msg: messageCreate})
	f.mu.Unlock()
	select {
	case f.notifyCh <- struct{}{}:
	default:
	}
	return &discord.Message{}, nil
}

func (f *fakeDeliveryClient) CreateDMChannel(userID snowflake.ID, _ ...rest.RequestOpt) (*discord.DMChannel, error) {
	chID := f.dmUserToCh[userID]
	if chID == 0 {
		chID = userID + 9000
	}
	var dm discord.DMChannel
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","type":1}`, chID.String())), &dm); err != nil {
		return nil, err
	}
	return &dm, nil
}

func (f *fakeDeliveryClient) CreateWebhookMessage(webhookID snowflake.ID, webhookToken string, messageCreate discord.WebhookMessageCreate, _ rest.CreateWebhookMessageParams, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	f.webhookMsgs = append(f.webhookMsgs, recordedWebhookMsg{WebhookID: webhookID, Token: webhookToken, Msg: messageCreate})
	f.mu.Unlock()
	select {
	case f.notifyCh <- struct{}{}:
	default:
	}
	return &discord.Message{}, nil
}

func TestEnvelopeStamperAndValidation(t *testing.T) {
	prof := services.ServiceProfile{
		ServiceID:   "avatio",
		DisplayName: "Avatio",
		Issuer:      "https://oidc.cloudflare.com/accounts/acc1",
		Subject:     "worker:w1",
		URL:         "https://avatio.me",
		IconURL:     "https://avatio.me/icon.png",
		BrandColor:  0x3B82F6,
	}

	p, err := NormalizeAndValidatePayload(NotificationPayload{
		Topic:    "feedback",
		Severity: "warning",
		Title:    "New user report",
		Body:     "Details here",
	}, prof)
	if err != nil {
		t.Fatalf("NormalizeAndValidatePayload: %v", err)
	}

	stamped := StampMessage(prof, p)
	if !strings.HasPrefix(stamped.Content, "[Avatio]") {
		t.Fatalf("expected [Avatio] badge prefix in content, got %q", stamped.Content)
	}
	if stamped.Embed.Author == nil || stamped.Embed.Author.Name != "Avatio" {
		t.Fatalf("expected Embed Author Avatio, got %+v", stamped.Embed.Author)
	}
	if stamped.Embed.Color != 0xF59E0B {
		t.Fatalf("expected warning color 0xF59E0B, got 0x%x", stamped.Embed.Color)
	}
	if stamped.Embed.Footer == nil || stamped.Embed.Footer.Text != "service: avatio • topic: feedback" {
		t.Fatalf("unexpected footer: %+v", stamped.Embed.Footer)
	}
	if stamped.WebhookCreate.Username != "Avatio" {
		t.Fatalf("expected webhook persona username Avatio, got %q", stamped.WebhookCreate.Username)
	}
}

func TestDispatcherRouteResolutionWebhookAndDMFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	az := authz.NewAuthorizer(st, []snowflake.ID{100}, nil)
	disp := NewDispatcher(st, az, nil, 16)
	client := newFakeDeliveryClient()
	disp.SetClient(client)

	dCtx, cancel := context.WithCancel(ctx)
	disp.Start(dCtx)
	defer func() {
		cancel()
		sCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sCancel()
		disp.Shutdown(sCtx)
	}()

	prof := services.ServiceProfile{
		ServiceID:   "avatio",
		DisplayName: "Avatio",
		BrandColor:  0x3B82F6,
	}

	// 1. No route configured -> Owner DM fallback (channel 9900).
	if _, err := disp.Enqueue(prof, NotificationPayload{Topic: "feedback", Title: "DM fallback"}); err != nil {
		t.Fatalf("enqueue 1: %v", err)
	}
	<-client.notifyCh

	// 2. Add webhook route -> uses webhook persona delivery.
	if _, err := st.UpsertNotificationRoute(ctx, store.NotificationRoute{
		ServiceID:    "avatio",
		Topic:        "feedback",
		GuildID:      "1000",
		ChannelID:    "2000",
		WebhookID:    "3000",
		WebhookToken: "secret-tok",
	}); err != nil {
		t.Fatalf("upsert route: %v", err)
	}

	if _, err := disp.Enqueue(prof, NotificationPayload{Topic: "feedback", Title: "Webhook delivery"}); err != nil {
		t.Fatalf("enqueue 2: %v", err)
	}
	<-client.notifyCh

	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.channelMsgs) != 1 || client.channelMsgs[0].ChannelID != 9900 {
		t.Fatalf("expected 1 owner DM fallback on channel 9900, got %+v", client.channelMsgs)
	}
	if len(client.webhookMsgs) != 1 || client.webhookMsgs[0].WebhookID != 3000 {
		t.Fatalf("expected 1 webhook message on 3000, got %+v", client.webhookMsgs)
	}
}

func TestParseDiscordWebhookURL(t *testing.T) {
	valid := []struct {
		url string
		id  string
		tok string
	}{
		{"https://discord.com/api/webhooks/123456789012345678/abc_DEF-123", "123456789012345678", "abc_DEF-123"},
		{"https://discord.com/api/v10/webhooks/123456789012345678/tok.en_1-2", "123456789012345678", "tok.en_1-2"},
		{"https://ptb.discord.com/api/webhooks/123456789012345678/abc_DEF-123", "123456789012345678", "abc_DEF-123"},
		{"https://canary.discord.com/api/v9/webhooks/123456789012345678/abc_DEF-123", "123456789012345678", "abc_DEF-123"},
	}
	for _, tc := range valid {
		id, tok, err := parseDiscordWebhookURL(tc.url)
		if err != nil || id != tc.id || tok != tc.tok {
			t.Fatalf("url %q: got id=%q tok=%q err=%v", tc.url, id, tok, err)
		}
	}

	invalid := []string{
		"https://evil.example/api/webhooks/123456789012345678/abc",
		"http://discord.com/api/webhooks/123456789012345678/abc",
		"https://user:pass@discord.com/api/webhooks/123456789012345678/abc",
		"https://discord.com:443/api/webhooks/123456789012345678/abc",
		"https://discord.com/api/webhooks/123456789012345678/abc?wait=true",
		"https://discord.com/api/webhooks/123456789012345678/abc#frag",
		"https://discord.com/api/v10/../webhooks/123456789012345678/abc",
		"https://discord.com/api//webhooks/123456789012345678/abc",
		"https://discord.com/api/webhooks/123456789012345678/abc/extra",
		"https://discord.com/api/webhooks/123456789012345678/abc/",
		"https://discord.com/foo/webhooks/123456789012345678/abc",
		"https://discord.com/api/vX/webhooks/123456789012345678/abc",
		"https://discord.com/api/webhooks/not-a-snowflake/abc",
		"https://discord.com/api/webhooks/123456789012345678/bad%20tok",
	}
	for _, raw := range invalid {
		if _, _, err := parseDiscordWebhookURL(raw); err == nil {
			t.Fatalf("expected invalid webhook URL rejected: %q", raw)
		}
	}
}

func TestRouteTopicValidationAndStatusDBBeforePresence(t *testing.T) {
	if !isValidRouteTopic("*") || !isValidRouteTopic("feedback") || !isValidRouteTopic("deploy.v2_ok-1") {
		t.Fatal("expected valid route topics accepted")
	}
	for _, bad := range []string{"", "UPPER", "bad topic", "../x", "-lead", strings.Repeat("a", 65)} {
		if isValidRouteTopic(bad) {
			t.Fatalf("expected invalid route topic rejected: %q", bad)
		}
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close(ctx)

	b := &Bot{store: st, logger: slog.Default()}
	err = b.saveAndApplyBotStatus(ctx, store.BotStatusEntry{
		BotName:      "liria",
		Message:      "hello",
		ActivityType: int(discord.ActivityTypeGame),
		SetBy:        "123",
	})
	if !errors.Is(err, errStatusSaveFailed) {
		t.Fatalf("expected DB failure returned before presence update, got %v", err)
	}
}

func TestLiriaCommandsGuildLockedAndFlattened(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 6 {
		t.Fatalf("expected 6 commands (status, whoami, route, test, profile, help), got %d", len(cmds))
	}

	expectedNames := map[string]bool{
		"status":  false,
		"whoami":  false,
		"route":   false,
		"test":    false,
		"profile": false,
		"help":    false,
	}
	subCmds := make(map[string]map[string]bool)

	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if sc.Name == "liria" {
			t.Fatalf("bot-name prefix top-level command /%s is forbidden", sc.Name)
		}
		if _, known := expectedNames[sc.Name]; !known {
			t.Fatalf("unexpected top-level command %q", sc.Name)
		}
		expectedNames[sc.Name] = true
		if sc.Name == "profile" {
			if !sc.DefaultMemberPermissions.OK || sc.DefaultMemberPermissions.Value == nil || *sc.DefaultMemberPermissions.Value != discord.PermissionManageGuild {
				t.Fatalf("/profile must require PermissionManageGuild")
			}
		}
		if len(sc.IntegrationTypes) != 1 || sc.IntegrationTypes[0] != discord.ApplicationIntegrationTypeGuildInstall {
			t.Fatalf("%s must force GuildInstall only", sc.Name)
		}
		if len(sc.Contexts) != 1 || sc.Contexts[0] != discord.InteractionContextTypeGuild {
			t.Fatalf("%s must force Guild context only", sc.Name)
		}
		if len(sc.Options) > 0 {
			m := make(map[string]bool)
			for _, opt := range sc.Options {
				if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok {
					m[sub.Name] = true
				}
			}
			if len(m) > 0 {
				subCmds[sc.Name] = m
			}
		}
	}

	for name, seen := range expectedNames {
		if !seen {
			t.Fatalf("missing expected command %q", name)
		}
	}
	for _, s := range []string{"set", "history"} {
		if !subCmds["status"][s] {
			t.Fatalf("status command missing subcommand %q", s)
		}
	}
	for _, s := range []string{"add", "remove", "list"} {
		if !subCmds["route"][s] {
			t.Fatalf("route command missing subcommand %q", s)
		}
	}
}

type fakeRouteRest struct {
	channels map[snowflake.ID]discord.Channel
	webhooks map[snowflake.ID]discord.Webhook
}

func (f *fakeRouteRest) GetChannel(channelID snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	ch, ok := f.channels[channelID]
	if !ok {
		return nil, fmt.Errorf("channel %s not found", channelID)
	}
	return ch, nil
}

func (f *fakeRouteRest) GetWebhookWithToken(webhookID snowflake.ID, _ string, _ ...rest.RequestOpt) (discord.Webhook, error) {
	wh, ok := f.webhooks[webhookID]
	if !ok {
		return nil, fmt.Errorf("webhook %s not found", webhookID)
	}
	return wh, nil
}

func makeLiriaTextChannel(id, guildID snowflake.ID, chType discord.ChannelType) discord.GuildTextChannel {
	var ch discord.GuildTextChannel
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","guild_id":"%s","type":%d,"name":"notify"}`, id, guildID, chType)), &ch)
	return ch
}

func makeIncomingWebhook(id, guildID, channelID snowflake.ID) discord.IncomingWebhook {
	var wh discord.IncomingWebhook
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","type":1,"guild_id":"%s","channel_id":"%s","name":"wh","token":"tok"}`, id, guildID, channelID)), &wh)
	return wh
}

func TestValidateRouteTargetCrossGuildAndWebhookBounds(t *testing.T) {
	ctx := context.Background()
	rc := &fakeRouteRest{
		channels: map[snowflake.ID]discord.Channel{
			2001: makeLiriaTextChannel(2001, 1000, discord.ChannelTypeGuildText),
			2002: makeLiriaTextChannel(2002, 1000, discord.ChannelTypeGuildText),
			3001: makeLiriaTextChannel(3001, 9999, discord.ChannelTypeGuildText),
		},
		webhooks: map[snowflake.ID]discord.Webhook{
			5001: makeIncomingWebhook(5001, 1000, 2001),
			5002: makeIncomingWebhook(5002, 1000, 2002),
			5003: makeIncomingWebhook(5003, 9999, 3001),
		},
	}

	if _, _, err := validateRouteTarget(ctx, rc, 1000, 0, ""); err == nil {
		t.Fatal("expected zero channel ID rejected")
	}
	if _, _, err := validateRouteTarget(ctx, rc, 1000, 3001, ""); err == nil {
		t.Fatal("expected cross-guild channel rejected")
	}
	if _, _, err := validateRouteTarget(ctx, rc, 1000, 2001, "https://discord.com/api/webhooks/5003/tok"); err == nil {
		t.Fatal("expected external guild webhook rejected")
	}
	if _, _, err := validateRouteTarget(ctx, rc, 1000, 2001, "https://discord.com/api/webhooks/5002/tok"); err == nil {
		t.Fatal("expected mismatched channel webhook rejected")
	}
	wid, tok, err := validateRouteTarget(ctx, rc, 1000, 2001, "https://discord.com/api/webhooks/5001/tok")
	if err != nil || wid != "5001" || tok != "tok" {
		t.Fatalf("expected matching guild/channel webhook accepted, got wid=%s tok=%s err=%v", wid, tok, err)
	}
}

func TestFilterVisibleRoutesGuildScoping(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	az := authz.NewAuthorizer(st, []snowflake.ID{1}, nil)
	if _, err := az.ApplyAdminSnapshot(ctx, "avatio", 1, []store.ServiceAdminInput{
		{DiscordUserID: "200", DisplayName: "svc-admin"},
	}, 24*time.Hour); err != nil {
		t.Fatalf("ApplyAdminSnapshot: %v", err)
	}

	routes := []store.NotificationRoute{
		{ServiceID: "avatio", Topic: "t1", GuildID: "1000", ChannelID: "11"},
		{ServiceID: "avatio", Topic: "t2", GuildID: "2000", ChannelID: "22"},
		{ServiceID: "other", Topic: "t3", GuildID: "1000", ChannelID: "33"},
	}

	ownerVisible := filterVisibleRoutes(ctx, az, 1, 1000, routes)
	if len(ownerVisible) != 3 {
		t.Fatalf("expected owner to see all 3 routes, got %d", len(ownerVisible))
	}

	adminVisible := filterVisibleRoutes(ctx, az, 200, 1000, routes)
	if len(adminVisible) != 1 || adminVisible[0].ChannelID != "11" {
		t.Fatalf("expected service admin in guild 1000 to see only avatio route in guild 1000, got %+v", adminVisible)
	}
}

func TestEnvelopeStamperEnforces6000RuneEmbedCap(t *testing.T) {
	prof := services.ServiceProfile{
		ServiceID:   "avatio",
		DisplayName: strings.Repeat("A", 120),
		BrandColor:  0x3B82F6,
	}
	var fields []NotificationField
	for i := 0; i < 10; i++ {
		fields = append(fields, NotificationField{
			Name:  fmt.Sprintf("Field-%d-%s", i, strings.Repeat("N", 50)),
			Value: strings.Repeat("X", 950),
		})
	}
	p, err := NormalizeAndValidatePayload(NotificationPayload{
		Topic:  "feedback",
		Title:  strings.Repeat("T", 256),
		Body:   strings.Repeat("B", 4000),
		Fields: fields,
	}, prof)
	if err != nil {
		t.Fatalf("NormalizeAndValidatePayload: %v", err)
	}
	stamped := StampMessage(prof, p)
	total := utf8.RuneCountInString(stamped.Embed.Title) + utf8.RuneCountInString(stamped.Embed.Description)
	if stamped.Embed.Author != nil {
		total += utf8.RuneCountInString(stamped.Embed.Author.Name)
	}
	if stamped.Embed.Footer != nil {
		total += utf8.RuneCountInString(stamped.Embed.Footer.Text)
	}
	for _, f := range stamped.Embed.Fields {
		total += utf8.RuneCountInString(f.Name) + utf8.RuneCountInString(f.Value)
	}
	if total > maxEmbedTotalRunes {
		t.Fatalf("expected total embed runes <= %d, got %d", maxEmbedTotalRunes, total)
	}
}

func TestDispatcherConcurrentEnqueueAndShutdownNoLostJobs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close(ctx) }()

	if _, err := st.UpsertNotificationRoute(ctx, store.NotificationRoute{
		ServiceID: "avatio",
		Topic:     "feedback",
		GuildID:   "1",
		ChannelID: "123",
	}); err != nil {
		t.Fatalf("upsert route: %v", err)
	}

	var delivered atomic.Int32
	fake := &countingDeliveryClient{delivered: &delivered}
	d := NewDispatcher(st, authz.NewAuthorizer(st, []snowflake.ID{1}, nil), nil, 256)
	d.SetClient(fake)
	d.Start(ctx)

	prof := services.ServiceProfile{ServiceID: "avatio", DisplayName: "Avatio", BrandColor: 0x3B82F6}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := d.Enqueue(prof, NotificationPayload{
					Topic: "feedback",
					Title: fmt.Sprintf("msg-%d-%d", id, j),
				}); err == nil {
					accepted.Add(1)
				}
			}
		}(i)
	}
	time.Sleep(5 * time.Millisecond)
	shCtx, shCancel := context.WithTimeout(ctx, 10*time.Second)
	defer shCancel()
	d.Shutdown(shCtx)
	wg.Wait()

	if _, err := d.Enqueue(prof, NotificationPayload{Topic: "feedback", Title: "after-shutdown"}); !errors.Is(err, ErrDispatcherClosed) {
		t.Fatalf("expected ErrDispatcherClosed after Shutdown, got %v", err)
	}
	if got, want := delivered.Load(), accepted.Load(); got != want {
		t.Fatalf("delivered=%d != accepted=%d (jobs lost during shutdown)", got, want)
	}
}

type countingDeliveryClient struct {
	delivered *atomic.Int32
}

func (c *countingDeliveryClient) CreateMessage(_ snowflake.ID, _ discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	c.delivered.Add(1)
	return &discord.Message{}, nil
}

func (c *countingDeliveryClient) CreateDMChannel(_ snowflake.ID, _ ...rest.RequestOpt) (*discord.DMChannel, error) {
	return &discord.DMChannel{}, nil
}

func (c *countingDeliveryClient) CreateWebhookMessage(_ snowflake.ID, _ string, _ discord.WebhookMessageCreate, _ rest.CreateWebhookMessageParams, _ ...rest.RequestOpt) (*discord.Message, error) {
	c.delivered.Add(1)
	return &discord.Message{}, nil
}

func TestLiriaClampRunesAndJoinLinesWithinLimit(t *testing.T) {
	if got := clampRunes("あいうえお", 4); got != "あいう…" || utf8.RuneCountInString(got) != 4 {
		t.Fatalf("unexpected clampRunes result: %q (len=%d)", got, utf8.RuneCountInString(got))
	}
	if got := clampRunes("short", 10); got != "short" {
		t.Fatalf("expected unchanged short string, got %q", got)
	}

	var lines []string
	for i := 0; i < 60; i++ {
		lines = append(lines, fmt.Sprintf("- route-%02d: %s", i, strings.Repeat("x", 45)))
	}
	joined := joinLinesWithinLimit("**通知ルート一覧**:\n", lines, 2000)
	if n := utf8.RuneCountInString(joined); n > 2000 {
		t.Fatalf("expected joined lines <= 2000 runes, got %d", n)
	}
	if !strings.Contains(joined, "-# 他 ") {
		t.Fatalf("expected truncation summary line, got %q", joined)
	}
}
