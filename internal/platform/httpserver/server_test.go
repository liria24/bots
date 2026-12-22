package httpserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/liria24/bots/internal/bots/liria"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/oidc"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/vrcitems"
)

type fakeOnboardingRest struct {
	mu            sync.Mutex
	sent          map[snowflake.ID]int
	tokenResp     *discord.AccessTokenResponse
	oauthUser     *discord.OAuth2User
	guild         *discord.RestGuild
	member        *discord.Member
	channelType   discord.ChannelType
	guildChannels []discord.GuildChannel
	dmChannelID   snowflake.ID
	createDMErr   error
}

func (f *fakeOnboardingRest) GetAccessToken(_ snowflake.ID, _ string, _ string, _ string, _ ...rest.RequestOpt) (*discord.AccessTokenResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenResp, nil
}
func (f *fakeOnboardingRest) GetCurrentUser(_ string, _ ...rest.RequestOpt) (*discord.OAuth2User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.oauthUser != nil {
		return f.oauthUser, nil
	}
	return &discord.OAuth2User{User: discord.User{ID: 4242}}, nil
}
func (f *fakeOnboardingRest) GetGuild(guildID snowflake.ID, _ bool, _ ...rest.RequestOpt) (*discord.RestGuild, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.guild != nil {
		return f.guild, nil
	}
	return &discord.RestGuild{
		Guild: discord.Guild{ID: guildID, Name: "Test Guild", OwnerID: 4242},
	}, nil
}
func (f *fakeOnboardingRest) GetMember(_ snowflake.ID, _ snowflake.ID, _ ...rest.RequestOpt) (*discord.Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.member != nil {
		return f.member, nil
	}
	return nil, &rest.Error{
		Response: &http.Response{StatusCode: http.StatusNotFound},
		Code:     rest.JSONErrorCodeMissingAccess,
		Message:  "Unknown Member",
	}
}
func (f *fakeOnboardingRest) CreateDMChannel(_ snowflake.ID, _ ...rest.RequestOpt) (*discord.DMChannel, error) {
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
func (f *fakeOnboardingRest) GetChannel(id snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	f.mu.Lock()
	chType := f.channelType
	f.mu.Unlock()
	var ch discord.GuildTextChannel
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","guild_id":"777","type":%d,"name":"items"}`, id, chType)), &ch)
	return ch, nil
}
func (f *fakeOnboardingRest) GetGuildChannels(_ snowflake.ID, _ ...rest.RequestOpt) ([]discord.GuildChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.guildChannels, nil
}
func (f *fakeOnboardingRest) CreateMessage(channelID snowflake.ID, _ discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	if f.sent == nil {
		f.sent = make(map[snowflake.ID]int)
	}
	f.sent[channelID]++
	f.mu.Unlock()
	return &discord.Message{}, nil
}

func makeFakeTextGuildChannel(id, guildID snowflake.ID, name string) discord.GuildTextChannel {
	var ch discord.GuildTextChannel
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","guild_id":"%s","type":0,"name":%q}`, id, guildID, name)), &ch)
	return ch
}

func assertNoDevJargon(t *testing.T, body string) {
	t.Helper()
	for _, forbidden := range []string{"Webhook", "webhook", "クリーンアップ", "Guild ID", "CSRF", "状態トークン", "issuer", "認可コード", "`/setup`"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("user-facing HTML leaked developer jargon %q: %s", forbidden, body)
		}
	}
}

func newTestOIDCServer(t *testing.T) (*httptest.Server, *ecdsa.PrivateKey) {
	t.Helper()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ec key: %v", err)
	}
	byteLen := (ecKey.Curve.Params().BitSize + 7) / 8
	xPad := make([]byte, byteLen)
	yPad := make([]byte, byteLen)
	copy(xPad[byteLen-len(ecKey.X.Bytes()):], ecKey.X.Bytes())
	copy(yPad[byteLen-len(ecKey.Y.Bytes()):], ecKey.Y.Bytes())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{
				map[string]any{
					"kty": "EC",
					"kid": "k1",
					"use": "sig",
					"alg": "ES256",
					"crv": "P-256",
					"x":   base64.RawURLEncoding.EncodeToString(xPad),
					"y":   base64.RawURLEncoding.EncodeToString(yPad),
				},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, ecKey
}

func signBearer(t *testing.T, key *ecdsa.PrivateKey, iss, jti string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss":       iss,
		"aud":       oidc.DefaultAudience,
		"sub":       "worker:avatio-1",
		"execution": "deployed",
		"jti":       jti,
		"exp":       time.Now().Add(time.Minute).Unix(),
	})
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return "Bearer " + s
}

func TestHTTPServerEndpointsAndSecurityBounds(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	jwksSrv, key := newTestOIDCServer(t)
	reg, err := services.NewRegistry([]services.ServiceProfile{
		{
			ServiceID:   "avatio",
			DisplayName: "Avatio",
			Issuer:      jwksSrv.URL,
			Subject:     "worker:avatio-1",
		},
	}, services.WithAllowLocalhostHTTP(true))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	verifier := oidc.NewVerifier(reg, oidc.DefaultAudience)
	az := authz.NewAuthorizer(st, []snowflake.ID{1}, nil)
	disp := liria.NewDispatcher(st, az, nil, 16)

	onboard := vrcitems.NewOnboardingManager(st, 999, "sec", "https://bot.example/oauth/vrc-items/callback", "state-sec", nil)
	defer onboard.Shutdown()
	fakeRest := &fakeOnboardingRest{
		channelType:   discord.ChannelTypeGuildText,
		guildChannels: []discord.GuildChannel{makeFakeTextGuildChannel(555, 777, "items")},
		tokenResp:     &discord.AccessTokenResponse{AccessToken: "at"},
		dmChannelID:   9001,
	}
	onboard.SetRestClient(fakeRest)

	srv := NewServer(
		Config{PublicBaseURL: "https://bot.example"},
		verifier,
		az,
		disp,
		onboard,
		func() map[string]bool { return map[string]bool{"liria": true, "vrc-items": true, "tts": true} },
		nil,
	)
	handler := srv.Handler()

	// 1. /health returns 200 OK.
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /health 200, got %d", rec.Code)
	}

	// 2. Private bots MUST NOT have /install routes.
	for _, p := range []string{"/install/liria", "/install/tts"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected %s to return 404, got %d", p, w.Code)
		}
	}

	// 3. POST /v1/notify rejects >64 KiB payload with 413.
	bigBody := bytes.Repeat([]byte("a"), int(oidc.MaxPayloadBytes)+128)
	reqBig := httptest.NewRequest(http.MethodPost, "/v1/notify", bytes.NewReader(bigBody))
	reqBig.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-big"))
	recBig := httptest.NewRecorder()
	handler.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >64KiB body, got %d", recBig.Code)
	}

	// 4. POST /v1/notify returns 202 Accepted immediately.
	reqNotify := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(`{"topic":"feedback","title":"Hi","body":"msg"}`))
	reqNotify.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-notify-1"))
	recNotify := httptest.NewRecorder()
	handler.ServeHTTP(recNotify, reqNotify)
	if recNotify.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d (%s)", recNotify.Code, recNotify.Body.String())
	}

	// 5. PUT /v1/service/admins applies rev 5, ignores stale rev 4.
	reqAdm5 := httptest.NewRequest(http.MethodPut, "/v1/service/admins", strings.NewReader(`{"revision":5,"admins":[{"discord_user_id":"123456","display_name":"admin"}]}`))
	reqAdm5.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-adm-5"))
	recAdm5 := httptest.NewRecorder()
	handler.ServeHTTP(recAdm5, reqAdm5)
	if recAdm5.Code != http.StatusOK || !strings.Contains(recAdm5.Body.String(), `"applied":true`) {
		t.Fatalf("expected rev 5 applied, got %d %s", recAdm5.Code, recAdm5.Body.String())
	}

	reqAdm4 := httptest.NewRequest(http.MethodPut, "/v1/service/admins", strings.NewReader(`{"revision":4,"admins":[]}`))
	reqAdm4.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-adm-4"))
	recAdm4 := httptest.NewRecorder()
	handler.ServeHTTP(recAdm4, reqAdm4)
	if recAdm4.Code != http.StatusOK || !strings.Contains(recAdm4.Body.String(), `"status":"ignored_stale"`) {
		t.Fatalf("expected rev 4 ignored_stale, got %d %s", recAdm4.Code, recAdm4.Body.String())
	}

	// Missing/null admins field must be rejected with 400.
	reqAdmMissing := httptest.NewRequest(http.MethodPut, "/v1/service/admins", strings.NewReader(`{"revision":6}`))
	reqAdmMissing.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-adm-missing"))
	recAdmMissing := httptest.NewRecorder()
	handler.ServeHTTP(recAdmMissing, reqAdmMissing)
	if recAdmMissing.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admins field is omitted, got %d (%s)", recAdmMissing.Code, recAdmMissing.Body.String())
	}

	// 6. GET /install/vrc-items sets state cookie + redirects with identify (no webhook.incoming), callback sends DM setup card.
	reqInst := httptest.NewRequest(http.MethodGet, "/install/vrc-items", nil)
	recInst := httptest.NewRecorder()
	handler.ServeHTTP(recInst, reqInst)
	if recInst.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect from /install/vrc-items, got %d", recInst.Code)
	}
	loc := recInst.Header().Get("Location")
	if !strings.Contains(loc, "identify") || strings.Contains(loc, "webhook.incoming") {
		t.Fatalf("expected identify scope without webhook.incoming in redirect URL, got %s", loc)
	}
	cookies := recInst.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected CSRF state cookie")
	}

	reqCB := httptest.NewRequest(http.MethodGet, "/oauth/vrc-items/callback?code=c1&guild_id=777&state="+cookies[0].Value+"&iss=https://discord.com", nil)
	reqCB.AddCookie(cookies[0])
	recCB := httptest.NewRecorder()
	handler.ServeHTTP(recCB, reqCB)
	if recCB.Code != http.StatusOK {
		t.Fatalf("expected 200 callback, got %d: %s", recCB.Code, recCB.Body.String())
	}
	bodyCB := recCB.Body.String()
	assertNoDevJargon(t, bodyCB)
	if !strings.Contains(bodyCB, "https://discord.com/channels/@me/9001") {
		t.Fatalf("expected DM link in success HTML, got %s", bodyCB)
	}
	if fakeRest.sent[9001] != 1 {
		t.Fatalf("expected 1 DM message sent on callback, got %+v", fakeRest.sent)
	}

	// 7. POST /v1/notify returns 503 Service Unavailable once dispatcher has shut down.
	sCtx := t.Context()
	disp.Shutdown(sCtx)
	reqAfterShutdown := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(`{"topic":"feedback","title":"After"}`))
	reqAfterShutdown.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-notify-after"))
	recAfterShutdown := httptest.NewRecorder()
	handler.ServeHTTP(recAfterShutdown, reqAfterShutdown)
	if recAfterShutdown.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after dispatcher shutdown, got %d (%s)", recAfterShutdown.Code, recAfterShutdown.Body.String())
	}
}

func TestHTTPServerHardeningLimitsSecureCookieAndReplay(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	jwksSrv, key := newTestOIDCServer(t)
	reg, err := services.NewRegistry([]services.ServiceProfile{
		{
			ServiceID:   "avatio",
			DisplayName: "Avatio",
			Issuer:      jwksSrv.URL,
			Subject:     "worker:avatio-1",
		},
	}, services.WithAllowLocalhostHTTP(true))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	verifier := oidc.NewVerifier(reg, oidc.DefaultAudience)
	az := authz.NewAuthorizer(st, []snowflake.ID{1}, nil)
	disp := liria.NewDispatcher(st, az, nil, 16)
	defer disp.Shutdown(ctx)

	onboard := vrcitems.NewOnboardingManager(st, 999, "sec", "https://bots.example/oauth/vrc-items/callback", "state-sec", nil)
	defer onboard.Shutdown()
	fakeRest := &fakeOnboardingRest{
		channelType:   discord.ChannelTypeGuildText,
		guildChannels: []discord.GuildChannel{makeFakeTextGuildChannel(555, 777, "items")},
		tokenResp:     &discord.AccessTokenResponse{AccessToken: "at"},
		dmChannelID:   9001,
	}
	onboard.SetRestClient(fakeRest)

	srv := NewServer(
		Config{PublicBaseURL: "https://bots.example"},
		verifier,
		az,
		disp,
		onboard,
		nil,
		nil,
	)
	handler := srv.Handler()

	// 1. >256 admins rejected.
	many := make([]map[string]string, 257)
	for i := range many {
		many[i] = map[string]string{"discord_user_id": fmt.Sprintf("%d", 100000+i), "display_name": "u"}
	}
	bodyMany, _ := json.Marshal(map[string]any{"revision": 1, "admins": many})
	reqMany := httptest.NewRequest(http.MethodPut, "/v1/service/admins", bytes.NewReader(bodyMany))
	reqMany.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-many"))
	recMany := httptest.NewRecorder()
	handler.ServeHTTP(recMany, reqMany)
	if recMany.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >256 admins, got %d (%s)", recMany.Code, recMany.Body.String())
	}

	// 2. DisplayName > 128 runes rejected.
	longName := strings.Repeat("あ", 129)
	bodyName, _ := json.Marshal(map[string]any{
		"revision": 1,
		"admins":   []map[string]string{{"discord_user_id": "123456", "display_name": longName}},
	})
	reqName := httptest.NewRequest(http.MethodPut, "/v1/service/admins", bytes.NewReader(bodyName))
	reqName.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-longname"))
	recName := httptest.NewRecorder()
	handler.ServeHTTP(recName, reqName)
	if recName.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >128-rune display_name, got %d (%s)", recName.Code, recName.Body.String())
	}

	// 3. OAuth callback clears state cookie with Secure: true under HTTPS and rejects state replay.
	reqInst := httptest.NewRequest(http.MethodGet, "/install/vrc-items", nil)
	recInst := httptest.NewRecorder()
	handler.ServeHTTP(recInst, reqInst)
	cookies := recInst.Result().Cookies()
	if len(cookies) == 0 || !cookies[0].Secure {
		t.Fatalf("expected Secure state cookie on HTTPS base URL, got %+v", cookies)
	}

	reqCB1 := httptest.NewRequest(http.MethodGet, "/oauth/vrc-items/callback?code=c1&guild_id=777&state="+cookies[0].Value+"&iss=https://discord.com", nil)
	reqCB1.AddCookie(cookies[0])
	recCB1 := httptest.NewRecorder()
	handler.ServeHTTP(recCB1, reqCB1)
	if recCB1.Code != http.StatusOK {
		t.Fatalf("expected first callback 200, got %d: %s", recCB1.Code, recCB1.Body.String())
	}
	assertNoDevJargon(t, recCB1.Body.String())
	cleared := recCB1.Result().Cookies()
	if len(cleared) == 0 || cleared[0].MaxAge != -1 || !cleared[0].Secure {
		t.Fatalf("expected deleted state cookie with Secure:true, got %+v", cleared)
	}

	reqCB2 := httptest.NewRequest(http.MethodGet, "/oauth/vrc-items/callback?code=c1&guild_id=777&state="+cookies[0].Value+"&iss=https://discord.com", nil)
	reqCB2.AddCookie(cookies[0])
	recCB2 := httptest.NewRecorder()
	handler.ServeHTTP(recCB2, reqCB2)
	if recCB2.Code != http.StatusBadRequest {
		t.Fatalf("expected replayed state rejected with 400, got %d", recCB2.Code)
	}
	assertNoDevJargon(t, recCB2.Body.String())

	// 4. Error pages and DM fallback page contain zero developer jargon.
	for _, tc := range []struct {
		name   string
		target string
	}{
		{"cancel", "/oauth/vrc-items/callback?error=access_denied"},
		{"bad_iss", "/oauth/vrc-items/callback?iss=https://evil.example"},
		{"csrf_mismatch", "/oauth/vrc-items/callback?code=c1&guild_id=777&state=bad"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d", tc.name, rec.Code)
		}
		assertNoDevJargon(t, rec.Body.String())
	}

	// Missing guild_id returns 400 without jargon.
	freshState, _ := onboard.SignState()
	reqNoGuild := httptest.NewRequest(http.MethodGet, "/oauth/vrc-items/callback?code=c1&state="+freshState, nil)
	reqNoGuild.AddCookie(&http.Cookie{Name: oauthStateCookieName, Value: freshState})
	recNoGuild := httptest.NewRecorder()
	handler.ServeHTTP(recNoGuild, reqNoGuild)
	if recNoGuild.Code != http.StatusBadRequest {
		t.Fatalf("missing guild_id: expected 400, got %d", recNoGuild.Code)
	}
	assertNoDevJargon(t, recNoGuild.Body.String())

	// Non-manager returns 403 without jargon.
	fakeRest.oauthUser = &discord.OAuth2User{User: discord.User{ID: 9999}}
	permState, _ := onboard.SignState()
	reqPerm := httptest.NewRequest(http.MethodGet, "/oauth/vrc-items/callback?code=c1&guild_id=777&state="+permState, nil)
	reqPerm.AddCookie(&http.Cookie{Name: oauthStateCookieName, Value: permState})
	recPerm := httptest.NewRecorder()
	handler.ServeHTTP(recPerm, reqPerm)
	if recPerm.Code != http.StatusForbidden {
		t.Fatalf("non-manager: expected 403, got %d", recPerm.Code)
	}
	assertNoDevJargon(t, recPerm.Body.String())

	// DM fallback returns 200 with fallback channel link and zero jargon.
	fakeRest.oauthUser = &discord.OAuth2User{User: discord.User{ID: 4242}}
	fakeRest.createDMErr = &rest.Error{
		Response: &http.Response{StatusCode: http.StatusForbidden},
		Code:     rest.JSONErrorCodeCannotSendMessagesToThisUser,
		Message:  "Cannot send messages to this user",
	}
	fbState, _ := onboard.SignState()
	reqFB := httptest.NewRequest(http.MethodGet, "/oauth/vrc-items/callback?code=c1&guild_id=777&state="+fbState, nil)
	reqFB.AddCookie(&http.Cookie{Name: oauthStateCookieName, Value: fbState})
	recFB := httptest.NewRecorder()
	handler.ServeHTTP(recFB, reqFB)
	if recFB.Code != http.StatusOK {
		t.Fatalf("dm fallback: expected 200, got %d", recFB.Code)
	}
	assertNoDevJargon(t, recFB.Body.String())
	if !strings.Contains(recFB.Body.String(), "https://discord.com/channels/777/555") || !strings.Contains(recFB.Body.String(), "#items") {
		t.Fatalf("dm fallback missing channel link/name: %s", recFB.Body.String())
	}
}

func TestTelemetryEndpointAuthAndIsolation(t *testing.T) {
	jwksSrv, key := newTestOIDCServer(t)
	reg, err := services.NewRegistry([]services.ServiceProfile{
		{
			ServiceID:   "avatio",
			DisplayName: "Avatio",
			Issuer:      jwksSrv.URL,
			Subject:     "worker:avatio-1",
		},
	}, services.WithAllowLocalhostHTTP(true))
	if err != nil {
		t.Fatal(err)
	}
	verifier := oidc.NewVerifier(reg, oidc.DefaultAudience)

	// 1. Neither bearer token nor OIDC configured -> 503 auth_unavailable; /health remains 200 public.
	srvUnconf := NewServer(Config{}, nil, nil, nil, nil, nil, nil)
	hUnconf := srvUnconf.Handler()
	recHealth := httptest.NewRecorder()
	hUnconf.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("expected public /health 200, got %d", recHealth.Code)
	}
	rec503 := httptest.NewRecorder()
	hUnconf.ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "/v1/telemetry", nil))
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when auth unconfigured, got %d", rec503.Code)
	}

	// 2. Configured bearer token + OIDC verifier.
	srv := NewServer(Config{TelemetryBearerToken: "tel-secret"}, verifier, nil, nil, nil, nil, nil)
	srv.SetTelemetryProvider(func(_ context.Context) (any, error) {
		return map[string]any{"ok": true, "tier": "eco"}, nil
	})
	h := srv.Handler()

	// Missing auth -> 401.
	recNoAuth := httptest.NewRecorder()
	h.ServeHTTP(recNoAuth, httptest.NewRequest(http.MethodGet, "/v1/telemetry", nil))
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", recNoAuth.Code)
	}

	// Wrong token -> 401.
	reqBad := httptest.NewRequest(http.MethodGet, "/v1/telemetry", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong token, got %d", recBad.Code)
	}

	// Valid static bearer token -> 200.
	reqTok := httptest.NewRequest(http.MethodGet, "/v1/telemetry", nil)
	reqTok.Header.Set("Authorization", "Bearer tel-secret")
	recTok := httptest.NewRecorder()
	h.ServeHTTP(recTok, reqTok)
	if recTok.Code != http.StatusOK || !strings.Contains(recTok.Body.String(), `"tier":"eco"`) {
		t.Fatalf("expected 200 with bearer token, got %d (%s)", recTok.Code, recTok.Body.String())
	}

	// Valid OIDC token -> 200.
	reqOIDC := httptest.NewRequest(http.MethodGet, "/v1/telemetry", nil)
	reqOIDC.Header.Set("Authorization", signBearer(t, key, jwksSrv.URL, "jti-tel-1"))
	recOIDC := httptest.NewRecorder()
	h.ServeHTTP(recOIDC, reqOIDC)
	if recOIDC.Code != http.StatusOK || !strings.Contains(recOIDC.Body.String(), `"ok":true`) {
		t.Fatalf("expected 200 with OIDC token, got %d (%s)", recOIDC.Code, recOIDC.Body.String())
	}
}
