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

var callbackPageTmpl = template.Must(template.New("oauth_callback").Parse(`<!doctype html>
<html lang="ja">
<head><meta charset="utf-8"><title>{{.Title}}</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:48px auto;padding:0 16px;line-height:1.6;">
<h1>{{.Heading}}</h1>
<p>{{.Message}}</p>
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
		writeJSONError(w, http.StatusServiceUnavailable, "oauth_unconfigured", "vrc-items OAuth onboarding is not configured")
		return
	}
	state, err := s.onboarding.SignState()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "state_error", "failed to generate OAuth state")
		return
	}
	authURL, err := s.onboarding.BuildAuthorizeURL(state)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "oauth_unconfigured", err.Error())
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
		writeJSONError(w, http.StatusServiceUnavailable, "oauth_unconfigured", "onboarding manager not initialized")
		return
	}

	q := r.URL.Query()
	if errParam := q.Get("error"); errParam != "" {
		s.renderCallbackHTML(w, http.StatusBadRequest, "招待キャンセル", "連携がキャンセルされました", "Discord の認証画面でキャンセルされました。必要に応じて再度招待リンクからやり直してください。")
		return
	}

	// Verify optional iss parameter if supplied by authorization server.
	if iss := strings.TrimSpace(q.Get("iss")); iss != "" && iss != "https://discord.com" && iss != "https://discord.com/api" {
		s.renderCallbackHTML(w, http.StatusBadRequest, "認証エラー", "不正な issuer です", "Discord 以外からのリダイレクトは拒否されました。")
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
		s.renderCallbackHTML(w, http.StatusBadRequest, "セキュリティ検証失敗", "CSRF 検証に失敗しました", "状態トークンが一致しません。招待リンクからもう一度やり直してください。")
		return
	}
	if err := s.onboarding.VerifyState(state); err != nil {
		s.renderCallbackHTML(w, http.StatusBadRequest, "有効期限切れ", "状態トークンが無効または期限切れです", "もう一度招待リンクを開いてやり直してください。")
		return
	}

	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		s.renderCallbackHTML(w, http.StatusBadRequest, "コード欠落", "認可コードが見つかりません", "もう一度招待リンクからやり直してください。")
		return
	}

	res, err := s.onboarding.HandleOAuthCallback(r.Context(), code)
	if err != nil {
		if errors.Is(err, vrcitems.ErrUnsupportedChannelType) {
			s.renderCallbackHTML(w, http.StatusBadRequest, "チャンネル種別エラー", "テキストチャンネル以外は選択できません", "Forum / Media / Voice チャンネルは通知先として指定できません。Discord 上のセットアップカードまたは `/setup` からテキスト／アナウンスチャンネルを再選択してください。")
			return
		}
		s.logger.Error("vrc-items oauth callback failed", slog.Any("err", err))
		s.renderCallbackHTML(w, http.StatusBadGateway, "登録エラー", "連携処理中にエラーが発生しました", "しばらく待ってからサーバー上で `/setup` を実行してください。")
		return
	}

	s.renderCallbackHTML(w, http.StatusOK, "登録完了", "vrc-items の登録が完了しました",
		"通知先チャンネルの登録が完了し、一時 Webhook は自動クリーンアップされました。このページを閉じて Discord へお戻りください（Guild ID: "+res.GuildID.String()+"）。")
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

func (s *Server) renderCallbackHTML(w http.ResponseWriter, status int, title, heading, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = callbackPageTmpl.Execute(w, map[string]string{
		"Title":   title,
		"Heading": heading,
		"Message": message,
	})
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
