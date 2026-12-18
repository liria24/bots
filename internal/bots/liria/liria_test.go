package liria

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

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
	id, tok, err := parseDiscordWebhookURL("https://discord.com/api/webhooks/123456789012345678/abc_DEF-123")
	if err != nil || id != "123456789012345678" || tok != "abc_DEF-123" {
		t.Fatalf("unexpected parse result: id=%s tok=%s err=%v", id, tok, err)
	}
	if _, _, err := parseDiscordWebhookURL("https://evil.example/api/webhooks/123/abc"); err == nil {
		t.Fatal("expected non-discord webhook URL rejected")
	}
}

func TestLiriaCommandsGuildLockedAndFlattened(t *testing.T) {
	cmds := buildSlashCommands()
	if len(cmds) != 5 {
		t.Fatalf("expected 5 commands (status, whoami, route, test, help), got %d", len(cmds))
	}

	expectedNames := map[string]bool{
		"status": false,
		"whoami": false,
		"route":  false,
		"test":   false,
		"help":   false,
	}
	subCmds := make(map[string]map[string]bool)

	for _, cmd := range cmds {
		sc := cmd.(discord.SlashCommandCreate)
		if _, known := expectedNames[sc.Name]; !known {
			t.Fatalf("unexpected top-level command %q", sc.Name)
		}
		expectedNames[sc.Name] = true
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
