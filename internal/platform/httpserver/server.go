package httpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/bots/liria"
	"github.com/liria24/bots/internal/platform"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/oidc"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/vrcitems"
)

const oauthStateCookieName = "vrcitems_oauth_state"

type callbackPageData struct {
	Title          string
	Status         string // "success", "info", "error"
	Heading        string
	Message        string
	HintBefore     string
	HintCode       string
	HintAfter      string
	ActionURL      string
	ActionLabel    string
	ActionExternal bool
}

var callbackPageTmpl = template.Must(template.New("oauth_callback").Parse(`<!doctype html>
<html lang="ja">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} - vrc-items</title>
<style>
:root{color-scheme:light dark;--bg:#f6f7f9;--card:#fff;--border:#e5e7eb;--text:#111827;--muted:#4b5563;--hint-bg:#f3f4f6;--accent:#fc4d50;--accent-hover:#e13f42;--ok:#16a34a;--ok-bg:#dcfce7;--info:#2563eb;--info-bg:#dbeafe;--err:#dc2626;--err-bg:#fee2e2}
@media (prefers-color-scheme:dark){:root{--bg:#0f1117;--card:#181b23;--border:#2a2f3a;--text:#f3f4f6;--muted:#9ca3af;--hint-bg:#222631;--ok:#4ade80;--ok-bg:#143523;--info:#60a5fa;--info-bg:#172b4d;--err:#f87171;--err-bg:#3b181b}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:24px 16px;background:var(--bg);color:var(--text);font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","Hiragino Kaku Gothic ProN","Noto Sans JP",sans-serif;line-height:1.65}
main{width:100%;max-width:480px;background:var(--card);border:1px solid var(--border);border-radius:16px;padding:32px 28px;box-shadow:0 8px 30px rgba(0,0,0,.06);text-align:center}
.badge{width:56px;height:56px;margin:0 auto 18px;border-radius:999px;display:flex;align-items:center;justify-content:center;font-size:26px;font-weight:700}
.badge.success{background:var(--ok-bg);color:var(--ok)}
.badge.info{background:var(--info-bg);color:var(--info)}
.badge.error{background:var(--err-bg);color:var(--err)}
h1{margin:0 0 12px;font-size:22px;line-height:1.35;letter-spacing:-.01em}
p{margin:0;color:var(--muted);font-size:15px}
.hint{margin:20px 0 0;padding:12px 14px;border-radius:10px;background:var(--hint-bg);color:var(--muted);font-size:13px;line-height:1.55}
code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.92em;padding:1px 6px;border-radius:6px;background:rgba(127,127,127,.16);color:var(--text)}
.btn{display:inline-flex;align-items:center;justify-content:center;margin-top:22px;padding:12px 22px;border-radius:10px;background:var(--accent);color:#fff;font-size:15px;font-weight:600;text-decoration:none;transition:background-color .15s ease}
.btn:hover{background:var(--accent-hover)}
</style>
</head>
<body>
<main>
  <div class="badge {{.Status}}" aria-hidden="true">{{if eq .Status "success"}}✓{{else if eq .Status "info"}}i{{else}}!{{end}}</div>
  <h1>{{.Heading}}</h1>
  <p>{{.Message}}</p>
  {{if or .HintBefore .HintCode .HintAfter}}<div class="hint">{{.HintBefore}}{{if .HintCode}}<code>{{.HintCode}}</code>{{end}}{{.HintAfter}}</div>{{end}}
  {{if and .ActionURL .ActionLabel}}<a class="btn" href="{{.ActionURL}}"{{if .ActionExternal}} target="_blank" rel="noopener noreferrer"{{end}}>{{.ActionLabel}}</a>{{end}}
</main>
</body>
</html>`))

// HealthProvider supplies current module statuses for GET /health.
type HealthProvider func() map[string]bool

// Config configures the shared HTTP server module.
type Config struct {
	Addr                 string
	PublicBaseURL        string
	TelemetryBearerToken string
}

// Server serves /health, OIDC-authenticated /v1/notify (202) and /v1/service/admins,
// auth-protected /v1/telemetry, and public vrc-items OAuth2 onboarding endpoints.
type Server struct {
	cfg         Config
	verifier    *oidc.Verifier
	authz       *authz.Authorizer
	dispatcher  *liria.Dispatcher
	onboarding  *vrcitems.OnboardingManager
	healthFn    HealthProvider
	telemetryFn atomic.Pointer[func(context.Context) (any, error)]
	logger      *slog.Logger

	server  *http.Server
	healthy atomic.Bool
}

// SetTelemetryProvider registers the handler backing GET /v1/telemetry.
func (s *Server) SetTelemetryProvider(fn func(context.Context) (any, error)) {
	if fn == nil {
		s.telemetryFn.Store(nil)
		return
	}
	s.telemetryFn.Store(&fn)
}

// NewServer constructs the HTTP Server module.
func NewServer(
	cfg Config,
	verifier *oidc.Verifier,
	az *authz.Authorizer,
	dispatcher *liria.Dispatcher,
	onboarding *vrcitems.OnboardingManager,
	healthFn HealthProvider,
	logger *slog.Logger,
) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	if strings.TrimSpace(cfg.Addr) == "" {
		cfg.Addr = ":8080"
	}
	s := &Server{
		cfg:        cfg,
		verifier:   verifier,
		authz:      az,
		dispatcher: dispatcher,
		onboarding: onboarding,
		healthFn:   healthFn,
		logger:     logger.With(slog.String("module", "http")),
	}
	s.server = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s
}

// Name returns the supervisor module name.
func (s *Server) Name() string { return "http" }

// ShutdownPriority stops HTTP ingress before worker and dispatcher tiers drain.
func (s *Server) ShutdownPriority() int { return platform.ShutdownPriorityIngress }

// Healthy reports whether the HTTP server is currently listening.
func (s *Server) Healthy() bool { return s.healthy.Load() }

// Handler builds the HTTP router (also exposed for httptest tests).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /v1/telemetry", s.handleTelemetry)
	mux.HandleFunc("POST /v1/notify", s.handleNotify)
	mux.HandleFunc("PUT /v1/service/admins", s.handleServiceAdmins)
	mux.HandleFunc("GET /install/vrc-items", s.handleInstallVRCItems)
	mux.HandleFunc("GET /oauth/vrc-items/callback", s.handleOAuthCallback)
	return mux
}

// Start binds and serves HTTP traffic until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	s.healthy.Store(true)
	defer s.healthy.Store(false)

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("http server listening", slog.String("addr", ln.Addr().String()))
		if err := s.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

// Shutdown gracefully drains HTTP connections.
func (s *Server) Shutdown(ctx context.Context) error {
	s.healthy.Store(false)
	if s.server != nil {
		return s.server.Shutdown(ctx)
	}
	return nil
}

// handleHealth never contacts VOICEVOX so Serverless auto-sleep remains unaffected.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	var modules map[string]bool
	if s.healthFn != nil {
		modules = s.healthFn()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"modules": modules,
	})
}

func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateTelemetry(w, r) {
		return
	}
	fnPtr := s.telemetryFn.Load()
	if fnPtr == nil || *fnPtr == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "telemetry_unavailable", "telemetry provider is not configured")
		return
	}
	snap, err := (*fnPtr)(r.Context())
	if err != nil {
		s.logger.Error("telemetry snapshot failed", slog.Any("err", err))
		writeJSONError(w, http.StatusInternalServerError, "telemetry_error", "failed to read telemetry snapshot")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) authenticateTelemetry(w http.ResponseWriter, r *http.Request) bool {
	bearerToken := strings.TrimSpace(s.cfg.TelemetryBearerToken)
	if bearerToken == "" && s.verifier == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth_unavailable", "telemetry authentication is not configured")
		return false
	}
	authzHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authzHeader) < 7 || !strings.EqualFold(authzHeader[:7], "Bearer ") {
		writeJSONError(w, http.StatusUnauthorized, "missing_bearer", "Authorization: Bearer token is required")
		return false
	}
	token := strings.TrimSpace(authzHeader[7:])
	if token == "" {
		writeJSONError(w, http.StatusUnauthorized, "missing_bearer", "Authorization: Bearer token is required")
		return false
	}
	if bearerToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(bearerToken)) == 1 {
		return true
	}
	if s.verifier != nil {
		if _, err := s.verifier.Verify(r.Context(), token); err == nil {
			return true
		} else {
			s.logger.Warn("telemetry oidc auth rejected", slog.Any("err", err))
		}
	}
	writeJSONError(w, http.StatusUnauthorized, "invalid_token", "telemetry authorization failed")
	return false
}

func (s *Server) handleNotify(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, oidc.MaxPayloadBytes)

	id, ok := s.authenticateOIDC(w, r)
	if !ok {
		return
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds 64 KiB limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_body", "failed to read request body")
		return
	}

	var payload liria.NotificationPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid JSON payload")
		return
	}

	jobID, err := s.dispatcher.Enqueue(id.Service, payload)
	if err != nil {
		if errors.Is(err, liria.ErrQueueFull) || errors.Is(err, liria.ErrDispatcherClosed) {
			writeJSONError(w, http.StatusServiceUnavailable, "queue_unavailable", err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_payload", err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":     "accepted",
		"job_id":     jobID,
		"service_id": id.Service.ServiceID,
	})
}

type adminSyncRequest struct {
	Revision        int64 `json:"revision"`
	LeaseTTLSeconds int64 `json:"lease_ttl_seconds,omitempty"`
	Admins          []struct {
		DiscordUserID string `json:"discord_user_id"`
		DisplayName   string `json:"display_name,omitempty"`
	} `json:"admins"`
}

func (s *Server) handleServiceAdmins(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, oidc.MaxPayloadBytes)

	id, ok := s.authenticateOIDC(w, r)
	if !ok {
		return
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds 64 KiB limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_body", "failed to read request body")
		return
	}

	var req adminSyncRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid JSON payload")
		return
	}
	if req.Revision <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_revision", "revision must be a positive integer")
		return
	}
	if req.Admins == nil {
		writeJSONError(w, http.StatusBadRequest, "missing_admins", "admins field is required (use [] to clear all admins)")
		return
	}
	if len(req.Admins) > 256 {
		writeJSONError(w, http.StatusBadRequest, "too_many_admins", "admins must contain at most 256 entries")
		return
	}

	inputs := make([]store.ServiceAdminInput, 0, len(req.Admins))
	for _, a := range req.Admins {
		uid := strings.TrimSpace(a.DiscordUserID)
		if uid == "" {
			continue
		}
		if _, err := snowflake.Parse(uid); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_discord_user_id", "discord_user_id must be a valid Discord snowflake")
			return
		}
		displayName := strings.TrimSpace(a.DisplayName)
		if utf8.RuneCountInString(displayName) > 128 {
			writeJSONError(w, http.StatusBadRequest, "display_name_too_long", "display_name must be at most 128 characters")
			return
		}
		inputs = append(inputs, store.ServiceAdminInput{
			DiscordUserID: uid,
			DisplayName:   displayName,
		})
	}

	var leaseTTL time.Duration
	if req.LeaseTTLSeconds > 0 {
		leaseTTL = time.Duration(req.LeaseTTLSeconds) * time.Second
	}

	res, err := s.authz.ApplyAdminSnapshot(r.Context(), id.Service.ServiceID, req.Revision, inputs, leaseTTL)
	if err != nil {
		s.logger.Error("failed to apply admin snapshot",
			slog.String("service_id", id.Service.ServiceID),
			slog.Int64("revision", req.Revision),
			slog.Any("err", err),
		)
		writeJSONError(w, http.StatusInternalServerError, "sync_failed", "failed to persist admin snapshot")
		return
	}

	statusLabel := "applied"
	if !res.Applied {
		statusLabel = "ignored_stale"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           statusLabel,
		"applied":          res.Applied,
		"service_id":       id.Service.ServiceID,
		"current_revision": res.CurrentRevision,
		"active_count":     res.ActiveCount,
	})
}

func (s *Server) handleInstallVRCItems(w http.ResponseWriter, r *http.Request) {
	if s.onboarding == nil || !s.onboarding.IsOAuthConfigured() {
		s.logger.Warn("vrc-items install requested while oauth is unconfigured")
		s.renderCallbackPage(w, http.StatusServiceUnavailable, callbackPageData{
			Title:   "準備中です",
			Status:  "info",
			Heading: "ただいま招待リンクを準備中です",
			Message: "しばらく時間をおいてから、もう一度お試しください。",
		})
		return
	}
	state, err := s.onboarding.SignState()
	if err != nil {
		s.logger.Error("failed to sign oauth state", slog.Any("err", err))
		s.renderCallbackPage(w, http.StatusInternalServerError, callbackPageData{
			Title:       "エラー",
			Status:      "error",
			Heading:     "招待ページを開けませんでした",
			Message:     "一時的なエラーが発生しました。もう一度お試しください。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度試す",
		})
		return
	}
	authURL, err := s.onboarding.BuildAuthorizeURL(state)
	if err != nil {
		s.logger.Error("failed to build authorize url", slog.Any("err", err))
		s.renderCallbackPage(w, http.StatusServiceUnavailable, callbackPageData{
			Title:   "準備中です",
			Status:  "info",
			Heading: "ただいま招待リンクを準備中です",
			Message: "しばらく時間をおいてから、もう一度お試しください。",
		})
		return
	}

	isSecure := strings.HasPrefix(strings.ToLower(s.cfg.PublicBaseURL), "https://") || r.TLS != nil
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    state,
		Path:     "/oauth/vrc-items/callback",
		MaxAge:   900,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if s.onboarding == nil {
		s.logger.Warn("vrc-items oauth callback hit while onboarding manager is nil")
		s.renderCallbackPage(w, http.StatusServiceUnavailable, callbackPageData{
			Title:   "準備中です",
			Status:  "info",
			Heading: "ただいま設定サービスを準備中です",
			Message: "しばらく時間をおいてから、もう一度お試しください。",
		})
		return
	}

	q := r.URL.Query()
	if errParam := q.Get("error"); errParam != "" {
		s.renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Title:       "追加キャンセル",
			Status:      "info",
			Heading:     "追加がキャンセルされました",
			Message:     "Discord の画面でキャンセルされました。また追加したいときは下のボタンからいつでも始められます。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度追加する",
		})
		return
	}

	// Verify optional iss parameter if supplied by authorization server.
	if iss := strings.TrimSpace(q.Get("iss")); iss != "" && iss != "https://discord.com" && iss != "https://discord.com/api" {
		s.logger.Warn("vrc-items oauth callback rejected unexpected iss", slog.String("iss", iss))
		s.renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Title:       "確認エラー",
			Status:      "error",
			Heading:     "リクエストを確認できませんでした",
			Message:     "安全のため手続きを中断しました。下のボタンからもう一度追加をやり直してください。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度追加する",
		})
		return
	}

	state := q.Get("state")
	cookie, cErr := r.Cookie(oauthStateCookieName)
	isSecure := strings.HasPrefix(strings.ToLower(s.cfg.PublicBaseURL), "https://") || r.TLS != nil
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    "",
		Path:     "/oauth/vrc-items/callback",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
	if cErr != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		s.logger.Warn("vrc-items oauth callback state cookie mismatch", slog.Any("cookie_err", cErr))
		s.renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Title:       "有効期限切れ",
			Status:      "error",
			Heading:     "手続きの有効期限が切れました",
			Message:     "ページを開き直したか、別のブラウザからアクセスした可能性があります。お手数ですがもう一度お試しください。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度追加する",
		})
		return
	}
	if err := s.onboarding.VerifyState(state); err != nil {
		s.logger.Warn("vrc-items oauth callback invalid state", slog.Any("err", err))
		s.renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Title:       "有効期限切れ",
			Status:      "error",
			Heading:     "手続きの有効期限が切れました",
			Message:     "少し時間が経ったため、手続きを最初からやり直してください。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度追加する",
		})
		return
	}

	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		s.logger.Warn("vrc-items oauth callback missing code")
		s.renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Title:       "確認エラー",
			Status:      "error",
			Heading:     "認証情報を確認できませんでした",
			Message:     "お手数ですが、下のボタンからもう一度追加をやり直してください。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度追加する",
		})
		return
	}

	rawGuildID := strings.TrimSpace(q.Get("guild_id"))
	guildID, gErr := snowflake.Parse(rawGuildID)
	if rawGuildID == "" || gErr != nil || guildID == 0 {
		s.logger.Warn("vrc-items oauth callback missing or invalid guild_id", slog.String("guild_id", rawGuildID))
		s.renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Title:       "確認エラー",
			Status:      "error",
			Heading:     "追加先のサーバーを確認できませんでした",
			Message:     "お手数ですが、下のボタンからもう一度サーバーを選んで追加してください。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度追加する",
		})
		return
	}

	res, err := s.onboarding.HandleOAuthCallback(r.Context(), code, guildID)
	if err != nil {
		if errors.Is(err, vrcitems.ErrGuildManagePermissionRequired) {
			s.logger.Warn("vrc-items oauth callback rejected non-manager", slog.String("guild_id", guildID.String()), slog.String("user_id", res.InstallerUserID.String()))
			s.renderCallbackPage(w, http.StatusForbidden, callbackPageData{
				Title:      "権限が必要です",
				Status:     "error",
				Heading:    "このサーバーでの設定権限を確認できませんでした",
				Message:    "初期設定はサーバーの管理者または「サーバーを管理」権限を持つメンバーが行えます。",
				HintBefore: "権限をお持ちの方にサーバー内で ",
				HintCode:   "/setup",
				HintAfter:  " を実行していただいてください。",
			})
			return
		}
		s.logger.Error("vrc-items oauth callback failed", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		s.renderCallbackPage(w, http.StatusBadGateway, callbackPageData{
			Title:       "設定エラー",
			Status:      "error",
			Heading:     "設定の準備中にエラーが発生しました",
			Message:     "Bot の追加自体は完了している場合があります。少し待ってから Discord で確認してください。",
			HintBefore:  "案内が届かない場合は、サーバー内で ",
			HintCode:    "/setup",
			HintAfter:   " を実行して通知先を設定できます。",
			ActionURL:   "/install/vrc-items",
			ActionLabel: "もう一度試す",
		})
		return
	}

	if res.DMDelivered {
		actionURL := "https://discord.com/channels/@me"
		if res.DMChannelID != 0 {
			actionURL = "https://discord.com/channels/@me/" + res.DMChannelID.String()
		}
		s.renderCallbackPage(w, http.StatusOK, callbackPageData{
			Title:          "追加完了",
			Status:         "success",
			Heading:        "vrc-items を追加しました！",
			Message:        "Discord のダイレクトメッセージ（DM）に初期設定の案内をお送りしました。通知先チャンネルを選んでボタンを押すだけで設定が完了します。",
			HintBefore:     "DM が見当たらない場合は、サーバー内で ",
			HintCode:       "/setup",
			HintAfter:      " を実行しても設定できます。",
			ActionURL:      actionURL,
			ActionLabel:    "Discord の DM を開く",
			ActionExternal: true,
		})
		return
	}

	if res.DMFallbackToGuild && res.FallbackChannelID != 0 {
		chLabel := "サーバー内のテキストチャンネル"
		if name := strings.TrimSpace(res.FallbackChannelName); name != "" {
			chLabel = "サーバー内の #" + name
		}
		s.renderCallbackPage(w, http.StatusOK, callbackPageData{
			Title:          "追加完了",
			Status:         "success",
			Heading:        "vrc-items を追加しました！",
			Message:        "DM の受信設定がオフになっていたため、" + chLabel + " に初期設定メニューをお送りしました。",
			HintBefore:     "別のチャンネルで設定したい場合は、サーバー内で ",
			HintCode:       "/setup",
			HintAfter:      " を実行してください。",
			ActionURL:      "https://discord.com/channels/" + res.GuildID.String() + "/" + res.FallbackChannelID.String(),
			ActionLabel:    "Discord でチャンネルを開く",
			ActionExternal: true,
		})
		return
	}

	s.renderCallbackPage(w, http.StatusOK, callbackPageData{
		Title:          "追加完了",
		Status:         "success",
		Heading:        "vrc-items を追加しました！",
		Message:        "Discord へ戻り、通知を届けるチャンネルを選んで初期設定を完了してください。",
		HintBefore:     "サーバー内で ",
		HintCode:       "/setup",
		HintAfter:      " を実行すると、設定メニューが表示されます。",
		ActionURL:      "https://discord.com/channels/" + res.GuildID.String(),
		ActionLabel:    "Discord でサーバーを開く",
		ActionExternal: true,
	})
}

func (s *Server) authenticateOIDC(w http.ResponseWriter, r *http.Request) (oidc.VerifiedIdentity, bool) {
	if s.verifier == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "oidc_unavailable", "OIDC verifier not configured")
		return oidc.VerifiedIdentity{}, false
	}
	authzHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authzHeader) < 7 || !strings.EqualFold(authzHeader[:7], "Bearer ") {
		writeJSONError(w, http.StatusUnauthorized, "missing_bearer", "Authorization: Bearer token is required")
		return oidc.VerifiedIdentity{}, false
	}
	token := strings.TrimSpace(authzHeader[7:])
	id, err := s.verifier.Verify(r.Context(), token)
	if err != nil {
		s.logger.Warn("oidc auth rejected", slog.Any("err", err))
		writeJSONError(w, http.StatusUnauthorized, "invalid_token", "OIDC token verification failed")
		return oidc.VerifiedIdentity{}, false
	}
	return id, true
}

func (s *Server) renderCallbackPage(w http.ResponseWriter, status int, data callbackPageData) {
	if data.Status == "" {
		data.Status = "info"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = callbackPageTmpl.Execute(w, data)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"message": message,
	})
}
