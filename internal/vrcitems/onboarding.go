package vrcitems

import (
	"cmp"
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
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/store"
)

const (
	// Custom IDs for server-side setup cards and welcome confirmation cards.
	CustomIDSetupChannel     = "vrcitems:setup_channel"
	CustomIDSetupImageMode   = "vrcitems:setup_image_mode"
	CustomIDWelcomeOpenSetup = "vrcitems:welcome_open_setup"
	CustomIDWelcomeOpenHelp  = "vrcitems:welcome_open_help"

	// Stateless custom ID prefixes for DM Components V2 onboarding cards (max 64 chars <= 100).
	CustomIDDMSetupChannelPrefix = "vrcitems:dm_ch:"
	CustomIDDMSetupModePrefix    = "vrcitems:dm_mode:"
	CustomIDDMSetupPrevPrefix    = "vrcitems:dm_prev:"
	CustomIDDMSetupNextPrefix    = "vrcitems:dm_next:"
	CustomIDDMSetupConfirmPrefix = "vrcitems:dm_confirm:"

	dmChannelPageSize           = 25
	defaultDebounceDelay        = 18 * time.Second
	defaultStateTTL             = 15 * time.Minute
	defaultAsyncTaskTimeout     = 10 * time.Second
	defaultShutdownDrainTimeout = 5 * time.Second
	maxConsumedStates           = 4096

	onboardingAccentBrand   = 0xFC4D50
	onboardingAccentSuccess = 0x22C55E
)

var (
	ErrUnsupportedChannelType        = errors.New("vrcitems: channel must be a guild text or announcement channel")
	ErrChannelGuildMismatch          = errors.New("vrcitems: channel does not belong to target guild")
	ErrInvalidOAuthState             = errors.New("vrcitems: invalid or expired oauth state")
	ErrGuildManagePermissionRequired = errors.New("vrcitems: manage guild permission required")
	ErrMissingGuildID                = errors.New("vrcitems: missing guild_id")
)

// DMSetupActionKind identifies which control was interacted with on a DM onboarding card.
type DMSetupActionKind string

const (
	DMSetupActionChannel DMSetupActionKind = "ch"
	DMSetupActionMode    DMSetupActionKind = "mode"
	DMSetupActionPrev    DMSetupActionKind = "prev"
	DMSetupActionNext    DMSetupActionKind = "next"
	DMSetupActionConfirm DMSetupActionKind = "confirm"
)

// DMSetupAction holds parsed state encoded in a stateless DM onboarding custom ID.
type DMSetupAction struct {
	Kind      DMSetupActionKind
	GuildID   snowflake.ID
	ChannelID snowflake.ID
	ImageMode string
	Page      int
}

// DMChannelOption represents a selectable guild text or announcement channel in a DM dropdown.
type DMChannelOption struct {
	ID           snowflake.ID
	Name         string
	CategoryName string
	Type         discord.ChannelType
}

// DMSetupCardState holds inputs used to render the DM Components V2 onboarding card.
type DMSetupCardState struct {
	GuildID           snowflake.ID
	GuildName         string
	Channels          []DMChannelOption
	SelectedChannelID snowflake.ID
	ImageMode         string
	Page              int
	AvatarURL         string
	Notice            string
}

// GuildManagerVerifier abstracts REST calls needed to verify whether a user can manage a guild.
type GuildManagerVerifier interface {
	GetGuild(guildID snowflake.ID, withCounts bool, opts ...rest.RequestOpt) (*discord.RestGuild, error)
	GetMember(guildID snowflake.ID, userID snowflake.ID, opts ...rest.RequestOpt) (*discord.Member, error)
}

// OnboardingRestClient abstracts the Discord REST calls used by Path A (DM) & Path B (fallback) onboarding.
type OnboardingRestClient interface {
	GuildManagerVerifier
	GetAccessToken(clientID snowflake.ID, clientSecret string, code string, redirectURI string, opts ...rest.RequestOpt) (*discord.AccessTokenResponse, error)
	GetCurrentUser(bearerToken string, opts ...rest.RequestOpt) (*discord.OAuth2User, error)
	CreateDMChannel(userID snowflake.ID, opts ...rest.RequestOpt) (*discord.DMChannel, error)
	GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error)
	GetGuildChannels(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.GuildChannel, error)
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
}

// OAuthResult describes the outcome of Path A OAuth2 callback onboarding.
type OAuthResult struct {
	GuildID             snowflake.ID
	GuildName           string
	InstallerUserID     snowflake.ID
	DMDelivered         bool
	DMChannelID         snowflake.ID
	DMFallbackToGuild   bool
	FallbackChannelID   snowflake.ID
	FallbackChannelName string
}

// OnboardingManager handles:
//   - Path A: Discord OAuth2 invite (`bot applications.commands identify`) that identifies the
//     inviting admin, verifies ManageGuild/Owner permission, and delivers a Components V2 setup
//     card via DM (falling back to a guild text channel if DMs are closed).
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

	restMu       sync.RWMutex
	rest         OnboardingRestClient
	botAvatarURL string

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

// SetBotAvatarURL caches the bot's effective avatar URL for Components V2 onboarding headers.
func (m *OnboardingManager) SetBotAvatarURL(avatarURL string) {
	m.restMu.Lock()
	m.botAvatarURL = strings.TrimSpace(avatarURL)
	m.restMu.Unlock()
}

func (m *OnboardingManager) getBotAvatarURL() string {
	m.restMu.RLock()
	u := m.botAvatarURL
	m.restMu.RUnlock()
	return u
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
// `bot`, `applications.commands`, and `identify` (with minimal ViewChannel/SendMessages/EmbedLinks perms).
func (m *OnboardingManager) BuildAuthorizeURL(state string) (string, error) {
	if !m.IsOAuthConfigured() {
		return "", errors.New("vrcitems oauth2 is not configured")
	}
	q := url.Values{}
	q.Set("client_id", m.clientID.String())
	q.Set("response_type", "code")
	q.Set("redirect_uri", m.redirectURI)
	q.Set("scope", "bot applications.commands identify")
	// ViewChannel (1024) | SendMessages (2048) | EmbedLinks (16384) = 19456
	q.Set("permissions", strconv.FormatInt(int64(discord.PermissionViewChannel|discord.PermissionSendMessages|discord.PermissionEmbedLinks), 10))
	q.Set("state", state)
	return "https://discord.com/oauth2/authorize?" + q.Encode(), nil
}

// VerifyGuildManager checks via REST that userID is either the guild owner or holds
// Administrator / ManageGuild permissions in guildID (no privileged intents required).
func VerifyGuildManager(ctx context.Context, rc GuildManagerVerifier, guildID, userID snowflake.ID) (*discord.RestGuild, error) {
	if rc == nil {
		return nil, errors.New("vrcitems guild verifier not ready")
	}
	if guildID == 0 || userID == 0 {
		return nil, ErrGuildManagePermissionRequired
	}
	guild, err := rc.GetGuild(guildID, false, rest.WithCtx(ctx))
	if err != nil {
		return nil, err
	}
	if guild == nil {
		return nil, errors.New("vrcitems guild response empty")
	}
	if err := verifyGuildManagerWithGuild(ctx, rc, guild, userID); err != nil {
		return guild, err
	}
	return guild, nil
}

func verifyGuildManagerWithGuild(ctx context.Context, rc GuildManagerVerifier, guild *discord.RestGuild, userID snowflake.ID) error {
	if guild == nil {
		return errors.New("vrcitems guild response empty")
	}
	if guild.ID == 0 || userID == 0 {
		return ErrGuildManagePermissionRequired
	}
	if guild.OwnerID == userID {
		return nil
	}
	member, err := rc.GetMember(guild.ID, userID, rest.WithCtx(ctx))
	if err != nil {
		if IsMissingDiscordTargetErr(err) || IsForbiddenDiscordErr(err) {
			return ErrGuildManagePermissionRequired
		}
		return err
	}
	if member == nil {
		return ErrGuildManagePermissionRequired
	}
	var perms discord.Permissions
	for _, r := range guild.Roles {
		if r.ID == guild.ID || slices.Contains(member.RoleIDs, r.ID) {
			perms |= r.Permissions
		}
	}
	if !authz.CanManageGuildRoute(perms) {
		return ErrGuildManagePermissionRequired
	}
	return nil
}

// HandleOAuthCallback executes Path A:
//  1. Exchanges the OAuth2 code for a short-lived user access token.
//  2. In parallel, fetches the installing user ID (token is immediately discarded),
//     guild metadata/roles, and guild channels to minimize callback latency.
//  3. Verifies the user is Owner or holds ManageGuild/Administrator in guildID (guards against guild_id tampering).
//  4. Cancels any pending Path B GUILD_CREATE debounce timer for guildID.
//  5. Sends a Components V2 setup card via DM (falling back to a guild text channel when DMs are disabled).
func (m *OnboardingManager) HandleOAuthCallback(ctx context.Context, code string, guildID snowflake.ID) (OAuthResult, error) {
	rc := m.getRest()
	if rc == nil {
		return OAuthResult{}, errors.New("vrcitems rest client not ready")
	}
	if !m.IsOAuthConfigured() {
		return OAuthResult{}, errors.New("vrcitems oauth2 is not configured")
	}
	if guildID == 0 {
		return OAuthResult{}, ErrMissingGuildID
	}

	tokResp, err := rc.GetAccessToken(m.clientID, m.clientSecret, code, m.redirectURI, rest.WithCtx(ctx))
	if err != nil {
		return OAuthResult{}, fmt.Errorf("oauth token exchange: %w", err)
	}
	if tokResp == nil || strings.TrimSpace(tokResp.AccessToken) == "" {
		return OAuthResult{}, errors.New("oauth response missing access token")
	}

	// Token is used only once to identify the installing user and never persisted or logged.
	accessToken := tokResp.AccessToken
	var (
		user        *discord.OAuth2User
		userErr     error
		guild       *discord.RestGuild
		guildErr    error
		channels    []discord.GuildChannel
		channelsErr error
	)
	var wg sync.WaitGroup
	wg.Go(func() {
		user, userErr = rc.GetCurrentUser(accessToken, rest.WithCtx(ctx))
	})
	wg.Go(func() {
		guild, guildErr = rc.GetGuild(guildID, false, rest.WithCtx(ctx))
	})
	wg.Go(func() {
		channels, channelsErr = rc.GetGuildChannels(guildID, rest.WithCtx(ctx))
	})
	wg.Wait()

	if userErr != nil {
		return OAuthResult{}, fmt.Errorf("oauth fetch current user: %w", userErr)
	}
	if user == nil || user.ID == 0 {
		return OAuthResult{}, errors.New("oauth current user response empty")
	}

	res := OAuthResult{
		GuildID:         guildID,
		InstallerUserID: user.ID,
	}

	if guildErr != nil {
		return res, guildErr
	}
	if guild == nil {
		return res, errors.New("vrcitems guild response empty")
	}
	if err := verifyGuildManagerWithGuild(ctx, rc, guild, user.ID); err != nil {
		return res, err
	}
	res.GuildName = strings.TrimSpace(guild.Name)

	// Cancel any pending Path B GUILD_CREATE timer only after guild ownership/permission checks pass.
	m.CancelPendingOnboarding(guildID)

	if channelsErr != nil {
		return res, fmt.Errorf("list guild channels: %w", channelsErr)
	}
	channelOpts := CollectNotificationChannelOptions(channels)

	selectedChID := snowflake.ID(0)
	imageMode := ImageModeSafe
	initialPage := 0
	if m.store != nil {
		if existing, subErr := m.store.GetSubscription(ctx, guildID.String()); subErr == nil && existing != nil {
			if IsValidImageMode(existing.ImageMode) {
				imageMode = existing.ImageMode
			}
			if parsedID, pErr := snowflake.Parse(existing.ChannelID); pErr == nil {
				for idx, opt := range channelOpts {
					if opt.ID == parsedID {
						selectedChID = parsedID
						initialPage = idx / dmChannelPageSize
						break
					}
				}
			}
		}
	}

	avatarURL := m.getBotAvatarURL()
	dmMsg := BuildDMSetupCardMessage(DMSetupCardState{
		GuildID:           guildID,
		GuildName:         res.GuildName,
		Channels:          channelOpts,
		SelectedChannelID: selectedChID,
		ImageMode:         imageMode,
		Page:              initialPage,
		AvatarURL:         avatarURL,
	})

	dmCh, dmErr := rc.CreateDMChannel(user.ID, rest.WithCtx(ctx))
	if dmErr == nil && dmCh != nil && dmCh.ID() != 0 {
		if _, sendErr := rc.CreateMessage(dmCh.ID(), dmMsg, rest.WithCtx(ctx)); sendErr == nil {
			res.DMDelivered = true
			res.DMChannelID = dmCh.ID()
			return res, nil
		} else {
			dmErr = sendErr
		}
	}

	m.logger.Info("dm onboarding unavailable; falling back to guild channel setup card",
		slog.String("guild_id", guildID.String()),
		slog.String("user_id", user.ID.String()),
		slog.Any("err", dmErr),
	)

	targetID, targetName := m.postFallbackSetupCardWithChannels(
		ctx,
		rc,
		guildID,
		channels,
		guild.SystemChannelID,
		"DM の受信設定がオフだったため、こちらに初期設定メニューをお送りしました。",
	)
	if targetID != 0 {
		res.DMFallbackToGuild = true
		res.FallbackChannelID = targetID
		res.FallbackChannelName = targetName
	}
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
			// Already registered (e.g. via Path A or /setup) -> skip card!
			return
		}
	}

	rc := m.getRest()
	if rc == nil {
		return
	}
	m.postFallbackSetupCard(ctx, rc, guildID, systemChannelID, "")
}

func (m *OnboardingManager) postFallbackSetupCard(ctx context.Context, rc OnboardingRestClient, guildID snowflake.ID, systemChannelID *snowflake.ID, notice string) (snowflake.ID, string) {
	channels, err := rc.GetGuildChannels(guildID, rest.WithCtx(ctx))
	if err != nil {
		m.logger.Warn("failed to list guild channels for setup card", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return 0, ""
	}
	return m.postFallbackSetupCardWithChannels(ctx, rc, guildID, channels, systemChannelID, notice)
}

func (m *OnboardingManager) postFallbackSetupCardWithChannels(ctx context.Context, rc OnboardingRestClient, guildID snowflake.ID, channels []discord.GuildChannel, systemChannelID *snowflake.ID, notice string) (snowflake.ID, string) {
	targetID, targetName := pickSetupChannelWithName(channels, systemChannelID)
	if targetID == 0 {
		m.logger.Info("no suitable text channel found for setup card", slog.String("guild_id", guildID.String()))
		return 0, ""
	}

	if _, err := rc.CreateMessage(targetID, BuildSetupCardMessageWithOptions(m.getBotAvatarURL(), notice), rest.WithCtx(ctx)); err != nil {
		m.logger.Warn("failed to post setup card", slog.String("guild_id", guildID.String()), slog.String("channel_id", targetID.String()), slog.Any("err", err))
		return 0, ""
	}
	return targetID, targetName
}

func pickSetupChannelWithName(channels []discord.GuildChannel, systemChannelID *snowflake.ID) (snowflake.ID, string) {
	if systemChannelID != nil && *systemChannelID != 0 {
		for _, ch := range channels {
			if ch.ID() == *systemChannelID && ch.Type() == discord.ChannelTypeGuildText {
				return ch.ID(), ch.Name()
			}
		}
	}
	for _, ch := range channels {
		if ch.Type() == discord.ChannelTypeGuildText {
			return ch.ID(), ch.Name()
		}
	}
	for _, ch := range channels {
		if ch.Type() == discord.ChannelTypeGuildNews {
			return ch.ID(), ch.Name()
		}
	}
	return 0, ""
}

// CollectNotificationChannelOptions returns GuildText/GuildNews channels sorted with
// uncategorized channels first, then by category position/ID and channel position/ID.
func CollectNotificationChannelOptions(channels []discord.GuildChannel) []DMChannelOption {
	type categoryInfo struct {
		name string
		pos  int
		id   snowflake.ID
	}
	categories := make(map[snowflake.ID]categoryInfo)
	for _, ch := range channels {
		if ch.Type() == discord.ChannelTypeGuildCategory {
			categories[ch.ID()] = categoryInfo{
				name: strings.TrimSpace(ch.Name()),
				pos:  ch.Position(),
				id:   ch.ID(),
			}
		}
	}

	type sortable struct {
		opt    DMChannelOption
		hasCat bool
		catPos int
		catID  snowflake.ID
		pos    int
	}
	items := make([]sortable, 0, len(channels))
	for _, ch := range channels {
		if !IsAllowedNotificationChannelType(ch.Type()) {
			continue
		}
		var (
			hasCat  bool
			catPos  int
			catID   snowflake.ID
			catName string
		)
		if pid := ch.ParentID(); pid != nil && *pid != 0 {
			if cat, ok := categories[*pid]; ok {
				hasCat = true
				catPos = cat.pos
				catID = cat.id
				catName = cat.name
			}
		}
		items = append(items, sortable{
			opt: DMChannelOption{
				ID:           ch.ID(),
				Name:         ch.Name(),
				CategoryName: catName,
				Type:         ch.Type(),
			},
			hasCat: hasCat,
			catPos: catPos,
			catID:  catID,
			pos:    ch.Position(),
		})
	}

	slices.SortFunc(items, func(a, b sortable) int {
		if a.hasCat != b.hasCat {
			if !a.hasCat {
				return -1
			}
			return 1
		}
		if a.hasCat {
			if c := cmp.Compare(a.catPos, b.catPos); c != 0 {
				return c
			}
			if c := cmp.Compare(a.catID, b.catID); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.pos, b.pos); c != 0 {
			return c
		}
		return cmp.Compare(a.opt.ID, b.opt.ID)
	})

	out := make([]DMChannelOption, len(items))
	for i, it := range items {
		out[i] = it.opt
	}
	return out
}

// IsDMSetupCustomID reports whether customID belongs to a DM onboarding setup card.
func IsDMSetupCustomID(customID string) bool {
	return strings.HasPrefix(customID, CustomIDDMSetupChannelPrefix) ||
		strings.HasPrefix(customID, CustomIDDMSetupModePrefix) ||
		strings.HasPrefix(customID, CustomIDDMSetupPrevPrefix) ||
		strings.HasPrefix(customID, CustomIDDMSetupNextPrefix) ||
		strings.HasPrefix(customID, CustomIDDMSetupConfirmPrefix)
}

// BuildDMChannelSelectCustomID encodes state for the DM channel StringSelectMenu.
func BuildDMChannelSelectCustomID(guildID snowflake.ID, imageMode string, page int) string {
	return fmt.Sprintf("%s%s:%s:%d", CustomIDDMSetupChannelPrefix, guildID.String(), EncodeImageModeShort(imageMode), max(0, page))
}

// BuildDMModeSelectCustomID encodes state for the DM image-mode StringSelectMenu.
func BuildDMModeSelectCustomID(guildID, channelID snowflake.ID, page int) string {
	return fmt.Sprintf("%s%s:%s:%d", CustomIDDMSetupModePrefix, guildID.String(), channelID.String(), max(0, page))
}

// BuildDMPageCustomID encodes state for DM channel pagination buttons (prev/next have distinct prefixes).
func BuildDMPageCustomID(next bool, guildID, channelID snowflake.ID, imageMode string, targetPage int) string {
	prefix := CustomIDDMSetupPrevPrefix
	if next {
		prefix = CustomIDDMSetupNextPrefix
	}
	return fmt.Sprintf("%s%s:%s:%s:%d", prefix, guildID.String(), channelID.String(), EncodeImageModeShort(imageMode), max(0, targetPage))
}

// BuildDMConfirmCustomID encodes state for the DM setup confirm button.
func BuildDMConfirmCustomID(guildID, channelID snowflake.ID, imageMode string) string {
	return fmt.Sprintf("%s%s:%s:%s", CustomIDDMSetupConfirmPrefix, guildID.String(), channelID.String(), EncodeImageModeShort(imageMode))
}

// ParseDMSetupCustomID parses a stateless DM onboarding custom ID.
func ParseDMSetupCustomID(customID string) (DMSetupAction, bool) {
	switch {
	case strings.HasPrefix(customID, CustomIDDMSetupChannelPrefix):
		parts := strings.Split(strings.TrimPrefix(customID, CustomIDDMSetupChannelPrefix), ":")
		if len(parts) != 3 {
			return DMSetupAction{}, false
		}
		gid, err := snowflake.Parse(parts[0])
		if err != nil || gid == 0 {
			return DMSetupAction{}, false
		}
		mode, ok := DecodeImageModeShort(parts[1])
		if !ok {
			return DMSetupAction{}, false
		}
		page, err := strconv.Atoi(parts[2])
		if err != nil || page < 0 {
			return DMSetupAction{}, false
		}
		return DMSetupAction{Kind: DMSetupActionChannel, GuildID: gid, ImageMode: mode, Page: page}, true

	case strings.HasPrefix(customID, CustomIDDMSetupModePrefix):
		parts := strings.Split(strings.TrimPrefix(customID, CustomIDDMSetupModePrefix), ":")
		if len(parts) != 3 {
			return DMSetupAction{}, false
		}
		gid, err := snowflake.Parse(parts[0])
		if err != nil || gid == 0 {
			return DMSetupAction{}, false
		}
		cid, err := parseOptionalSnowflake(parts[1])
		if err != nil {
			return DMSetupAction{}, false
		}
		page, err := strconv.Atoi(parts[2])
		if err != nil || page < 0 {
			return DMSetupAction{}, false
		}
		return DMSetupAction{Kind: DMSetupActionMode, GuildID: gid, ChannelID: cid, Page: page}, true

	case strings.HasPrefix(customID, CustomIDDMSetupPrevPrefix), strings.HasPrefix(customID, CustomIDDMSetupNextPrefix):
		kind := DMSetupActionPrev
		raw := strings.TrimPrefix(customID, CustomIDDMSetupPrevPrefix)
		if strings.HasPrefix(customID, CustomIDDMSetupNextPrefix) {
			kind = DMSetupActionNext
			raw = strings.TrimPrefix(customID, CustomIDDMSetupNextPrefix)
		}
		parts := strings.Split(raw, ":")
		if len(parts) != 4 {
			return DMSetupAction{}, false
		}
		gid, err := snowflake.Parse(parts[0])
		if err != nil || gid == 0 {
			return DMSetupAction{}, false
		}
		cid, err := parseOptionalSnowflake(parts[1])
		if err != nil {
			return DMSetupAction{}, false
		}
		mode, ok := DecodeImageModeShort(parts[2])
		if !ok {
			return DMSetupAction{}, false
		}
		page, err := strconv.Atoi(parts[3])
		if err != nil || page < 0 {
			return DMSetupAction{}, false
		}
		return DMSetupAction{Kind: kind, GuildID: gid, ChannelID: cid, ImageMode: mode, Page: page}, true

	case strings.HasPrefix(customID, CustomIDDMSetupConfirmPrefix):
		parts := strings.Split(strings.TrimPrefix(customID, CustomIDDMSetupConfirmPrefix), ":")
		if len(parts) != 3 {
			return DMSetupAction{}, false
		}
		gid, err := snowflake.Parse(parts[0])
		if err != nil || gid == 0 {
			return DMSetupAction{}, false
		}
		cid, err := snowflake.Parse(parts[1])
		if err != nil || cid == 0 {
			return DMSetupAction{}, false
		}
		mode, ok := DecodeImageModeShort(parts[2])
		if !ok {
			return DMSetupAction{}, false
		}
		return DMSetupAction{Kind: DMSetupActionConfirm, GuildID: gid, ChannelID: cid, ImageMode: mode}, true

	default:
		return DMSetupAction{}, false
	}
}

func parseOptionalSnowflake(raw string) (snowflake.ID, error) {
	if raw == "0" {
		return 0, nil
	}
	return snowflake.Parse(raw)
}

// onboardingHeaderBlock builds a Section with a Small Thumbnail when avatarURL is non-empty,
// or returns the text blocks directly to avoid invalid Accessory-less Sections.
func onboardingHeaderBlock(avatarURL string, texts ...discord.TextDisplayComponent) []discord.ContainerSubComponent {
	if strings.TrimSpace(avatarURL) == "" {
		out := make([]discord.ContainerSubComponent, 0, len(texts))
		for _, t := range texts {
			out = append(out, t)
		}
		return out
	}
	sub := make([]discord.SectionSubComponent, 0, len(texts))
	for _, t := range texts {
		sub = append(sub, t)
	}
	return []discord.ContainerSubComponent{
		discord.NewSection(sub...).WithAccessory(
			discord.NewThumbnail(avatarURL).WithSize(discord.ThumbnailSizeSmall),
		),
	}
}

func buildImageModeOptions(selectedMode string) []discord.StringSelectMenuOption {
	if !IsValidImageMode(selectedMode) {
		selectedMode = ImageModeSafe
	}
	return []discord.StringSelectMenuOption{
		discord.NewStringSelectMenuOption("安全保護（おすすめ）", ImageModeSafe).
			WithDescription("R-18 等の画像は通常のチャンネルで自動非表示").
			WithDefault(selectedMode == ImageModeSafe),
		discord.NewStringSelectMenuOption("画像を常に表示", ImageModeAlways).
			WithDescription("年齢制限チャンネル向け").
			WithDefault(selectedMode == ImageModeAlways),
		discord.NewStringSelectMenuOption("画像を表示しない", ImageModeTextOnly).
			WithDescription("タイトルとリンクのみ表示").
			WithDefault(selectedMode == ImageModeTextOnly),
	}
}

// BuildDMSetupCardComponents builds the interactive Components V2 DM onboarding card.
func BuildDMSetupCardComponents(state DMSetupCardState) []discord.LayoutComponent {
	guildName := cmp.Or(strings.TrimSpace(state.GuildName), "サーバー")
	mode := state.ImageMode
	if !IsValidImageMode(mode) {
		mode = ImageModeSafe
	}

	selectedLabel := "未選択"
	if state.SelectedChannelID != 0 {
		selectedLabel = fmt.Sprintf("<#%s>", state.SelectedChannelID.String())
		for _, opt := range state.Channels {
			if opt.ID == state.SelectedChannelID {
				selectedLabel = fmt.Sprintf("**#%s**", clampTextRunes(opt.Name, 80))
				break
			}
		}
	}

	var summary strings.Builder
	if notice := strings.TrimSpace(state.Notice); notice != "" {
		summary.WriteString(notice)
		summary.WriteString("\n\n")
	}
	fmt.Fprintf(&summary, "通知先チャンネル: %s\n画像表示モード: **%s**", selectedLabel, FormatImageModeLabel(mode))

	items := make([]discord.ContainerSubComponent, 0, 10)
	items = append(items, onboardingHeaderBlock(
		state.AvatarURL,
		discord.NewTextDisplay("### 🛍️ vrc-items 初期設定"),
		discord.NewTextDisplay(fmt.Sprintf("**%s** への追加ありがとうございます！\n下のメニューから通知先チャンネルを選び、「この設定で登録する」を押してください。", clampTextRunes(guildName, 80))),
	)...)
	items = append(items,
		discord.NewTextDisplay(summary.String()),
		discord.NewSmallSeparator(),
	)

	if len(state.Channels) == 0 {
		items = append(items, discord.NewTextDisplay("選択できるテキスト／アナウンスチャンネルが見つかりませんでした。\nBot にチャンネルの閲覧・送信権限を付与したうえで、サーバー内で `/setup` を実行してください。"))
		return []discord.LayoutComponent{
			discord.NewContainer(items...).WithAccentColor(onboardingAccentBrand),
		}
	}

	totalPages := (len(state.Channels) + dmChannelPageSize - 1) / dmChannelPageSize
	page := min(max(0, state.Page), totalPages-1)
	start := page * dmChannelPageSize
	end := min(len(state.Channels), start+dmChannelPageSize)

	chOpts := make([]discord.StringSelectMenuOption, 0, end-start)
	for _, ch := range state.Channels[start:end] {
		label := "#" + clampTextRunes(cmp.Or(strings.TrimSpace(ch.Name), "channel"), 95)
		desc := "テキストチャンネル"
		emoji := "💬"
		if ch.Type == discord.ChannelTypeGuildNews {
			desc = "アナウンスチャンネル"
			emoji = "📢"
		}
		if cat := strings.TrimSpace(ch.CategoryName); cat != "" {
			desc = "カテゴリ: " + clampTextRunes(cat, 90)
		}
		chOpts = append(chOpts,
			discord.NewStringSelectMenuOption(label, ch.ID.String()).
				WithDescription(clampTextRunes(desc, 100)).
				WithEmoji(discord.NewComponentEmoji(emoji)).
				WithDefault(ch.ID == state.SelectedChannelID),
		)
	}

	placeholder := "通知先チャンネルを選択..."
	if totalPages > 1 {
		placeholder = fmt.Sprintf("通知先チャンネルを選択（%d / %d ページ）...", page+1, totalPages)
	}

	items = append(items,
		discord.NewActionRow(
			discord.NewStringSelectMenu(BuildDMChannelSelectCustomID(state.GuildID, mode, page), placeholder, chOpts...),
		),
		discord.NewActionRow(
			discord.NewStringSelectMenu(BuildDMModeSelectCustomID(state.GuildID, state.SelectedChannelID, page), "画像表示モードを選択（既定: 安全保護）", buildImageModeOptions(mode)...),
		),
	)

	rowItems := make([]discord.ActionRowSubComponent, 0, 3)
	if totalPages > 1 {
		rowItems = append(rowItems,
			discord.NewSecondaryButton("前へ", BuildDMPageCustomID(false, state.GuildID, state.SelectedChannelID, mode, max(0, page-1))).
				WithEmoji(discord.NewComponentEmoji("◀️")).
				WithDisabled(page == 0),
			discord.NewSecondaryButton("次へ", BuildDMPageCustomID(true, state.GuildID, state.SelectedChannelID, mode, min(totalPages-1, page+1))).
				WithEmoji(discord.NewComponentEmoji("▶️")).
				WithDisabled(page >= totalPages-1),
		)
	}
	confirmBtn := discord.NewSuccessButton("この設定で登録する", BuildDMConfirmCustomID(state.GuildID, state.SelectedChannelID, mode)).
		WithEmoji(discord.NewComponentEmoji("✅")).
		WithDisabled(state.SelectedChannelID == 0)
	rowItems = append(rowItems, confirmBtn)
	items = append(items, discord.NewActionRow(rowItems...))

	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(onboardingAccentBrand),
	}
}

// BuildDMSetupCardMessage wraps BuildDMSetupCardComponents into a Components V2 MessageCreate.
func BuildDMSetupCardMessage(state DMSetupCardState) discord.MessageCreate {
	return discord.NewMessageCreateV2(BuildDMSetupCardComponents(state)...)
}

// BuildDMSetupCompleteComponents renders the updated DM card shown after registration succeeds.
func BuildDMSetupCompleteComponents(guildName string, guildID, channelID snowflake.ID, imageMode, avatarURL, notice string) []discord.LayoutComponent {
	name := cmp.Or(strings.TrimSpace(guildName), "サーバー")
	var body strings.Builder
	fmt.Fprintf(&body,
		"**%s** の通知先を <#%s> に設定しました。\n画像表示モード: **%s**\n\n設定を変更したいときは、サーバー内で `/setup` または `/mode` をいつでも実行できます。",
		clampTextRunes(name, 80),
		channelID.String(),
		FormatImageModeLabel(imageMode),
	)
	if n := strings.TrimSpace(notice); n != "" {
		body.WriteString("\n\n")
		body.WriteString(n)
	}

	items := make([]discord.ContainerSubComponent, 0, 6)
	items = append(items, onboardingHeaderBlock(
		avatarURL,
		discord.NewTextDisplay("### ✅ 初期設定が完了しました！"),
		discord.NewTextDisplay(body.String()),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			discord.NewLinkButton("チャンネルを開く", fmt.Sprintf("https://discord.com/channels/%s/%s", guildID.String(), channelID.String())),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(onboardingAccentSuccess),
	}
}

// BuildInstallConfirmComponents builds the Components V2 confirmation card posted to the
// newly registered notification channel.
func BuildInstallConfirmComponents(channelID snowflake.ID, imageMode, avatarURL string) []discord.LayoutComponent {
	summary := fmt.Sprintf(
		"**現在の設定**\n• 通知先チャンネル: <#%s>\n• 画像表示モード: **%s**",
		channelID.String(),
		FormatImageModeSummary(imageMode),
	)

	items := make([]discord.ContainerSubComponent, 0, 8)
	items = append(items, onboardingHeaderBlock(
		avatarURL,
		discord.NewTextDisplay("### 🛍️ vrc-items の通知設定が完了しました"),
		discord.NewTextDisplay(fmt.Sprintf("このチャンネル（<#%s>）に、VRChat の新着アイテム情報が自動で届きます。", channelID.String())),
	)...)
	items = append(items,
		discord.NewTextDisplay(summary),
		discord.NewCollapsible(
			discord.NewCollapsibleItem(
				"よく使うコマンド・設定の変更",
				discord.NewTextDisplay(
					"`/setup` 通知先チャンネルを変更\n"+
						"`/mode` 画像の表示方法を変更\n"+
						"`/status` 現在の設定と最新状況を確認\n"+
						"`/help` 使い方とコマンド一覧を表示",
				),
			),
		),
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			discord.NewSecondaryButton("通知設定を変更", CustomIDWelcomeOpenSetup).WithEmoji(discord.NewComponentEmoji("⚙️")),
			discord.NewSecondaryButton("使い方を見る", CustomIDWelcomeOpenHelp).WithEmoji(discord.NewComponentEmoji("❓")),
		),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(onboardingAccentSuccess),
	}
}

// BuildInstallConfirmMessage wraps BuildInstallConfirmComponents into a Components V2 MessageCreate.
func BuildInstallConfirmMessage(channelID snowflake.ID, imageMode, avatarURL string) discord.MessageCreate {
	return discord.NewMessageCreateV2(BuildInstallConfirmComponents(channelID, imageMode, avatarURL)...)
}

// BuildSetupCardComponents builds the server-side interactive setup card using Components V2.
func BuildSetupCardComponents(avatarURL, notice string) []discord.LayoutComponent {
	channelSelect := discord.NewChannelSelectMenu(CustomIDSetupChannel, "通知先チャンネルを選択...").
		WithChannelTypes(discord.ChannelTypeGuildText, discord.ChannelTypeGuildNews)

	imageSelect := discord.NewStringSelectMenu(
		CustomIDSetupImageMode,
		"画像表示モードを選択（既定: 安全保護）",
		buildImageModeOptions(ImageModeSafe)...,
	)

	var desc strings.Builder
	if n := strings.TrimSpace(notice); n != "" {
		desc.WriteString(n)
		desc.WriteString("\n\n")
	}
	desc.WriteString("以下のメニューから通知先チャンネルを選択すると設定が完了します。\n※ テキストまたはアナウンスチャンネルを指定できます。")

	items := make([]discord.ContainerSubComponent, 0, 7)
	items = append(items, onboardingHeaderBlock(
		avatarURL,
		discord.NewTextDisplay("### 🛍️ vrc-items 通知設定"),
		discord.NewTextDisplay(desc.String()),
	)...)
	items = append(items,
		discord.NewSmallSeparator(),
		discord.NewActionRow(channelSelect),
		discord.NewActionRow(imageSelect),
	)
	return []discord.LayoutComponent{
		discord.NewContainer(items...).WithAccentColor(onboardingAccentBrand),
	}
}

// BuildSetupCardMessageWithOptions builds the server-side setup card message with optional avatar and notice.
func BuildSetupCardMessageWithOptions(avatarURL, notice string) discord.MessageCreate {
	return discord.NewMessageCreateV2(BuildSetupCardComponents(avatarURL, notice)...)
}

// BuildSetupCardMessage builds the interactive server-side onboarding setup card using Components V2.
func BuildSetupCardMessage() discord.MessageCreate {
	return BuildSetupCardMessageWithOptions("", "")
}

// IsAllowedNotificationChannelType permits only GuildText and GuildNews channels.
func IsAllowedNotificationChannelType(t discord.ChannelType) bool {
	return t == discord.ChannelTypeGuildText || t == discord.ChannelTypeGuildNews
}
