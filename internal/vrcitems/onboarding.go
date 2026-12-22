package vrcitems

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/store"
)

const (
	// Custom IDs for zero-command onboarding setup cards
	CustomIDSetupChannel   = "vrcitems:setup_channel"
	CustomIDSetupImageMode = "vrcitems:setup_image_mode"

	defaultDebounceDelay        = 18 * time.Second
	defaultStateTTL             = 15 * time.Minute
	defaultAsyncTaskTimeout     = 10 * time.Second
	defaultShutdownDrainTimeout = 5 * time.Second
	maxConsumedStates           = 4096
)

var (
	ErrUnsupportedChannelType = errors.New("vrcitems: channel must be a guild text or announcement channel")
	ErrChannelGuildMismatch   = errors.New("vrcitems: channel does not belong to target guild")
	ErrInvalidOAuthState      = errors.New("vrcitems: invalid or expired oauth state")
)

// OnboardingRestClient abstracts the Discord REST calls used by Path A & Path B onboarding.
type OnboardingRestClient interface {
	GetAccessToken(clientID snowflake.ID, clientSecret string, code string, redirectURI string, opts ...rest.RequestOpt) (*discord.AccessTokenResponse, error)
	DeleteWebhookWithToken(webhookID snowflake.ID, webhookToken string, opts ...rest.RequestOpt) error
	GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error)
	GetGuildChannels(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.GuildChannel, error)
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
}

// OAuthResult describes the outcome of Path A OAuth2 callback registration.
type OAuthResult struct {
	GuildID              snowflake.ID
	ChannelID            snowflake.ID
	TempWebhookCleanedUp bool
	ChannelRejected      bool
	ChannelType          discord.ChannelType
}

// OnboardingManager handles:
//   - Path A: Discord OAuth2 invite (`bot applications.commands webhook.incoming`) where the
//     temporary incoming webhook is immediately deleted and delivery switches to Bot CreateMessage.
//   - Path B: Profile-direct bot invite with 15-20s (18s) GUILD_CREATE debounce so OAuth2
//     callbacks never collide with duplicate setup cards.
type OnboardingManager struct {
	store                store.VRCItemsStore
	clientID             snowflake.ID
	clientSecret         string
	redirectURI          string
	stateSecret          []byte
	debounceDelay        time.Duration
	asyncTaskTimeout     time.Duration
	shutdownDrainTimeout time.Duration
	defaultSources       []string
	logger               *slog.Logger
	nowFn                func() time.Time

	restMu sync.RWMutex
	rest   OnboardingRestClient

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	pendingMu sync.Mutex
	pending   map[snowflake.ID]*time.Timer
	closed    bool

	consumedMu     sync.Mutex
	consumedStates map[string]time.Time
}

// OnboardingOption configures OnboardingManager.
type OnboardingOption func(*OnboardingManager)

// WithDebounceDelay overrides the Path B GUILD_CREATE debounce window (default 18s).
func WithDebounceDelay(d time.Duration) OnboardingOption {
	return func(m *OnboardingManager) {
		if d > 0 {
			m.debounceDelay = d
		}
	}
}

// WithDefaultSources sets the default catalog source IDs assigned to newly onboarded guilds.
func WithDefaultSources(sources []string) OnboardingOption {
	return func(m *OnboardingManager) {
		var clean []string
		for _, s := range sources {
			if t := strings.TrimSpace(s); t != "" {
				clean = append(clean, t)
			}
		}
		if len(clean) > 0 {
			m.defaultSources = clean
		}
	}
}

// WithSourceRegistry sets the default catalog source IDs from a SourceRegistry.
func WithSourceRegistry(reg *SourceRegistry) OnboardingOption {
	return func(m *OnboardingManager) {
		if ids := reg.IDs(); len(ids) > 0 {
			m.defaultSources = ids
		}
	}
}

// NewOnboardingManager creates an OnboardingManager.
func NewOnboardingManager(
	st store.VRCItemsStore,
	clientID snowflake.ID,
	clientSecret string,
	redirectURI string,
	stateSecret string,
	logger *slog.Logger,
	opts ...OnboardingOption,
) *OnboardingManager {
	if logger == nil {
		logger = slog.Default()
	}
	secret := []byte(strings.TrimSpace(stateSecret))
	if len(secret) == 0 {
		secret = make([]byte, 32)
		_, _ = rand.Read(secret)
		logger.Warn("OAUTH_STATE_SECRET not configured; using ephemeral signing key (OAuth state invalid across restarts)")
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	m := &OnboardingManager{
		store:                st,
		clientID:             clientID,
		clientSecret:         clientSecret,
		redirectURI:          strings.TrimRight(strings.TrimSpace(redirectURI), "/"),
		stateSecret:          secret,
		debounceDelay:        defaultDebounceDelay,
		asyncTaskTimeout:     defaultAsyncTaskTimeout,
		shutdownDrainTimeout: defaultShutdownDrainTimeout,
		bgCtx:                bgCtx,
		bgCancel:             bgCancel,
		defaultSources:       nil, // Empty subscribes to all registered sources in Broadcaster.
		logger:               logger.With(slog.String("component", "vrcitems-onboarding")),
		nowFn:                time.Now,
		pending:              make(map[snowflake.ID]*time.Timer),
		consumedStates:       make(map[string]time.Time),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// SetRestClient attaches the vrc-items REST client.
func (m *OnboardingManager) SetRestClient(c OnboardingRestClient) {
	m.restMu.Lock()
	m.rest = c
	m.restMu.Unlock()
}

func (m *OnboardingManager) getRest() OnboardingRestClient {
	m.restMu.RLock()
	c := m.rest
	m.restMu.RUnlock()
	return c
}

// IsOAuthConfigured reports whether Path A OAuth2 parameters are ready.
func (m *OnboardingManager) IsOAuthConfigured() bool {
	return m.clientID != 0 && m.clientSecret != "" && m.redirectURI != ""
}

// SignState creates an HMAC-SHA256 signed state parameter (`ts.nonce.sig`).
func (m *OnboardingManager) SignState() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	payload := fmt.Sprintf("%d.%s", m.nowFn().Unix(), hex.EncodeToString(nonce[:]))
	mac := hmac.New(sha256.New, m.stateSecret)
	_, _ = mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

// VerifyState validates the HMAC signature and freshness of an OAuth2 state token.
func (m *OnboardingManager) VerifyState(state string) error {
	parts := strings.Split(state, ".")
	if len(parts) != 3 {
		return ErrInvalidOAuthState
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return ErrInvalidOAuthState
	}
	issuedAt := time.Unix(ts, 0)
	now := m.nowFn()
	if now.Sub(issuedAt) > defaultStateTTL || issuedAt.Sub(now) > time.Minute {
		return ErrInvalidOAuthState
	}
	payload := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, m.stateSecret)
	_, _ = mac.Write([]byte(payload))
	expected := mac.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(got, expected) {
		return ErrInvalidOAuthState
	}
	nonce := parts[1]
	if nonce == "" {
		return ErrInvalidOAuthState
	}
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	if m.consumedStates == nil {
		m.consumedStates = make(map[string]time.Time)
	}
	for k, exp := range m.consumedStates {
		if !now.Before(exp) {
			delete(m.consumedStates, k)
		}
	}
	if _, used := m.consumedStates[nonce]; used {
		return ErrInvalidOAuthState
	}
	if len(m.consumedStates) >= maxConsumedStates {
		// Evict the entry expiring soonest so the map stays strictly bounded.
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range m.consumedStates {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(m.consumedStates, oldestKey)
		}
	}
	m.consumedStates[nonce] = issuedAt.Add(defaultStateTTL)
	return nil
}

// BuildAuthorizeURL constructs the Discord OAuth2 invite URL requesting
// `bot`, `applications.commands`, and `webhook.incoming` (with ManageGuild / SendMessages / EmbedLinks perms).
func (m *OnboardingManager) BuildAuthorizeURL(state string) (string, error) {
	if !m.IsOAuthConfigured() {
		return "", errors.New("vrcitems oauth2 is not configured")
	}
	q := url.Values{}
	q.Set("client_id", m.clientID.String())
	q.Set("response_type", "code")
	q.Set("redirect_uri", m.redirectURI)
	q.Set("scope", "bot applications.commands webhook.incoming")
	// ViewChannel (1024) | SendMessages (2048) | EmbedLinks (16384) = 19456
	q.Set("permissions", strconv.FormatInt(int64(discord.PermissionViewChannel|discord.PermissionSendMessages|discord.PermissionEmbedLinks), 10))
	q.Set("state", state)
	return "https://discord.com/oauth2/authorize?" + q.Encode(), nil
}

// HandleOAuthCallback executes Path A:
//  1. Exchanges OAuth2 code for token + temporary IncomingWebhook metadata.
//  2. Cancels any pending Path B GUILD_CREATE debounce timer for that guild.
//  3. In parallel, deletes the temporary webhook via DELETE /webhooks/{id}/{token}
//     (so 15-webhook limits (30007) and shared-IP webhook rate limits are never touched)
//     and validates channel type (only GuildText / GuildNews).
//  4. On unsupported channel types (Forum/Media), sends a fallback setup card asynchronously
//     and returns ErrUnsupportedChannelType.
//  5. Registers guild subscription in SQLite and sends the Bot confirmation message asynchronously.
func (m *OnboardingManager) HandleOAuthCallback(ctx context.Context, code string) (OAuthResult, error) {
	rc := m.getRest()
	if rc == nil {
		return OAuthResult{}, errors.New("vrcitems rest client not ready")
	}
	if !m.IsOAuthConfigured() {
		return OAuthResult{}, errors.New("vrcitems oauth2 is not configured")
	}

	tokResp, err := rc.GetAccessToken(m.clientID, m.clientSecret, code, m.redirectURI, rest.WithCtx(ctx))
	if err != nil {
		return OAuthResult{}, fmt.Errorf("oauth token exchange: %w", err)
	}
	if tokResp.Webhook == nil || tokResp.Webhook.ChannelID == 0 || tokResp.Webhook.GuildID == 0 {
		return OAuthResult{}, errors.New("oauth response missing incoming webhook channel metadata")
	}

	guildID := tokResp.Webhook.GuildID
	channelID := tokResp.Webhook.ChannelID
	res := OAuthResult{
		GuildID:   guildID,
		ChannelID: channelID,
	}

	// Cancel any pending Path B GUILD_CREATE timer immediately to prevent duplicate cards.
	m.CancelPendingOnboarding(guildID)

	// Delete the temporary incoming webhook in parallel with channel inspection.
	var (
		ch       discord.Channel
		chErr    error
		delErr   error
		triedDel bool
	)
	if tokResp.Webhook.ID() != 0 && tokResp.Webhook.Token != "" {
		triedDel = true
		whID := tokResp.Webhook.ID()
		whToken := tokResp.Webhook.Token
		var wg sync.WaitGroup
		wg.Go(func() {
			delErr = rc.DeleteWebhookWithToken(whID, whToken, rest.WithCtx(ctx))
		})
		wg.Go(func() {
			ch, chErr = rc.GetChannel(channelID, rest.WithCtx(ctx))
		})
		wg.Wait()
	} else {
		ch, chErr = rc.GetChannel(channelID, rest.WithCtx(ctx))
	}
	if triedDel {
		if delErr != nil {
			m.logger.Warn("failed to delete temporary incoming webhook",
				slog.String("guild_id", guildID.String()),
				slog.String("webhook_id", tokResp.Webhook.ID().String()),
				slog.Any("err", delErr),
			)
		} else {
			res.TempWebhookCleanedUp = true
		}
	}
	if chErr != nil {
		return res, fmt.Errorf("inspect selected channel: %w", chErr)
	}
	if guildCh, ok := ch.(discord.GuildChannel); !ok || guildCh.GuildID() != guildID {
		return res, ErrChannelGuildMismatch
	}
	res.ChannelType = ch.Type()

	if !IsAllowedNotificationChannelType(ch.Type()) {
		res.ChannelRejected = true
		// Send setup card asynchronously so the error page returns without waiting on extra Discord REST round-trips.
		m.runAsync("oauth_fallback_setup_card", func(asyncCtx context.Context) {
			m.postFallbackSetupCard(asyncCtx, rc, guildID, nil)
		})
		return res, ErrUnsupportedChannelType
	}

	existing, _ := m.store.GetSubscription(ctx, guildID.String())
	imageMode := ImageModeSafe
	sources := slices.Clone(m.defaultSources)
	if existing != nil {
		if IsValidImageMode(existing.ImageMode) {
			imageMode = existing.ImageMode
		}
		if len(existing.Sources) > 0 {
			sources = slices.Clone(existing.Sources)
		}
	}
	if _, err := m.store.UpsertSubscription(ctx, store.Subscription{
		GuildID:   guildID.String(),
		ChannelID: channelID.String(),
		Sources:   sources,
		ImageMode: imageMode,
	}); err != nil {
		return res, fmt.Errorf("save subscription: %w", err)
	}

	confirm := discord.NewMessageCreate().WithContent(
		fmt.Sprintf("✅ **vrc-items** の通知先を <#%s> に登録しました！\n以後の新着配信は Bot トークン経由で行われます（`/mode` で画像表示ポリシーを変更できます）。", channelID.String()),
	)
	m.runAsync("oauth_confirmation_message", func(asyncCtx context.Context) {
		if _, err := rc.CreateMessage(channelID, confirm, rest.WithCtx(asyncCtx)); err != nil {
			m.logger.Warn("failed to send onboarding confirmation message", slog.String("channel_id", channelID.String()), slog.Any("err", err))
		}
	})

	return res, nil
}

func (m *OnboardingManager) runAsync(taskName string, fn func(ctx context.Context)) {
	m.pendingMu.Lock()
	if m.closed {
		m.pendingMu.Unlock()
		return
	}
	m.bgWG.Add(1)
	m.pendingMu.Unlock()

	timeout := m.asyncTaskTimeout
	if timeout <= 0 {
		timeout = defaultAsyncTaskTimeout
	}
	parentCtx := m.bgCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	go func() {
		defer m.bgWG.Done()
		defer func() {
			if r := recover(); r != nil {
				m.logger.Error("onboarding async task panicked",
					slog.String("task", taskName),
					slog.Any("panic", r),
					slog.String("stack", string(debug.Stack())),
				)
			}
		}()
		taskCtx, cancel := context.WithTimeout(parentCtx, timeout)
		defer cancel()
		fn(taskCtx)
	}()
}

// ScheduleGuildOnboarding schedules Path B setup card delivery after debounceDelay (18s).
// If Path A completes during the debounce window, CancelPendingOnboarding prevents duplicate posting.
func (m *OnboardingManager) ScheduleGuildOnboarding(guildID snowflake.ID, systemChannelID *snowflake.ID) {
	if guildID == 0 {
		return
	}

	m.pendingMu.Lock()
	if m.closed {
		m.pendingMu.Unlock()
		return
	}
	if existing, ok := m.pending[guildID]; ok {
		existing.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(m.debounceDelay, func() {
		m.pendingMu.Lock()
		if m.closed || m.pending[guildID] != timer {
			m.pendingMu.Unlock()
			return
		}
		delete(m.pending, guildID)
		m.bgWG.Add(1)
		m.pendingMu.Unlock()

		defer m.bgWG.Done()
		parentCtx := m.bgCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
		defer cancel()
		m.runDebouncedSetup(ctx, guildID, systemChannelID)
	})
	m.pending[guildID] = timer
	m.pendingMu.Unlock()
}

// CancelPendingOnboarding cancels a scheduled Path B setup card for guildID.
func (m *OnboardingManager) CancelPendingOnboarding(guildID snowflake.ID) {
	m.pendingMu.Lock()
	if t, ok := m.pending[guildID]; ok {
		t.Stop()
		delete(m.pending, guildID)
	}
	m.pendingMu.Unlock()
}

// Shutdown stops all pending debounce timers and drains in-flight background tasks
// up to shutdownDrainTimeout before cancelling them.
func (m *OnboardingManager) Shutdown() {
	m.pendingMu.Lock()
	m.closed = true
	for gid, t := range m.pending {
		t.Stop()
		delete(m.pending, gid)
	}
	bgCancel := m.bgCancel
	drainTimeout := m.shutdownDrainTimeout
	m.pendingMu.Unlock()

	if drainTimeout <= 0 {
		drainTimeout = defaultShutdownDrainTimeout
	}

	done := make(chan struct{})
	go func() {
		m.bgWG.Wait()
		close(done)
	}()

	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()

	select {
	case <-done:
		if bgCancel != nil {
			bgCancel()
		}
	case <-timer.C:
		if bgCancel != nil {
			bgCancel()
		}
		<-done
	}
}

func (m *OnboardingManager) runDebouncedSetup(ctx context.Context, guildID snowflake.ID, systemChannelID *snowflake.ID) {
	if m.store != nil {
		sub, err := m.store.GetSubscription(ctx, guildID.String())
		if err != nil {
			m.logger.Error("check existing subscription during debounce", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return
		}
		if sub != nil {
			// Already registered (e.g. via Path A OAuth2 callback) -> skip card!
			return
		}
	}

	rc := m.getRest()
	if rc == nil {
		return
	}
	m.postFallbackSetupCard(ctx, rc, guildID, systemChannelID)
}

func (m *OnboardingManager) postFallbackSetupCard(ctx context.Context, rc OnboardingRestClient, guildID snowflake.ID, systemChannelID *snowflake.ID) {
	channels, err := rc.GetGuildChannels(guildID, rest.WithCtx(ctx))
	if err != nil {
		m.logger.Warn("failed to list guild channels for setup card", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return
	}
	targetID := pickSetupChannel(channels, systemChannelID)
	if targetID == 0 {
		m.logger.Info("no suitable text channel found for setup card", slog.String("guild_id", guildID.String()))
		return
	}

	if _, err := rc.CreateMessage(targetID, BuildSetupCardMessage(), rest.WithCtx(ctx)); err != nil {
		m.logger.Warn("failed to post setup card", slog.String("guild_id", guildID.String()), slog.String("channel_id", targetID.String()), slog.Any("err", err))
	}
}

func pickSetupChannel(channels []discord.GuildChannel, systemChannelID *snowflake.ID) snowflake.ID {
	if systemChannelID != nil && *systemChannelID != 0 {
		for _, ch := range channels {
			if ch.ID() == *systemChannelID && ch.Type() == discord.ChannelTypeGuildText {
				return ch.ID()
			}
		}
	}
	for _, ch := range channels {
		if ch.Type() == discord.ChannelTypeGuildText {
			return ch.ID()
		}
	}
	for _, ch := range channels {
		if ch.Type() == discord.ChannelTypeGuildNews {
			return ch.ID()
		}
	}
	return 0
}

// BuildSetupCardMessage builds the interactive zero-command onboarding setup card using Components V2.
func BuildSetupCardMessage() discord.MessageCreate {
	channelSelect := discord.NewChannelSelectMenu(CustomIDSetupChannel, "通知先チャンネルを選択...").
		WithChannelTypes(discord.ChannelTypeGuildText, discord.ChannelTypeGuildNews)

	imageSelect := discord.NewStringSelectMenu(
		CustomIDSetupImageMode,
		"画像表示モードを選択（任意・既定: 安全保護）",
		discord.NewStringSelectMenuOption("安全保護（既定: 警戒ワードの画像を非NSFW chで非表示）", ImageModeSafe),
		discord.NewStringSelectMenuOption("画像常時表示（NSFWチャンネル推奨）", ImageModeAlways),
		discord.NewStringSelectMenuOption("タイトル・リンクのみ（画像非表示）", ImageModeTextOnly),
	)

	container := discord.NewContainer(
		discord.NewTextDisplay("### 🛍️ vrc-items 新着通知セットアップ"),
		discord.NewTextDisplay("以下のメニューから通知先チャンネルを選択すると設定が完了します（コマンド入力不要）。\n※ テキスト／アナウンスチャンネルのみ指定できます。"),
		discord.NewSmallSeparator(),
		discord.NewActionRow(channelSelect),
		discord.NewActionRow(imageSelect),
	).WithAccentColor(0xFC4D50)

	return discord.NewMessageCreateV2(container)
}

// IsAllowedNotificationChannelType permits only GuildText and GuildNews channels.
func IsAllowedNotificationChannelType(t discord.ChannelType) bool {
	return t == discord.ChannelTypeGuildText || t == discord.ChannelTypeGuildNews
}
