package oidc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/liria24/bots/internal/platform/services"
)

const (
	// MaxPayloadBytes bounds incoming authenticated OIDC request payloads before reading full bodies.
	MaxPayloadBytes int64 = 64 * 1024
	// DefaultAudience is the required OIDC `aud` claim for Liria notifications & admin sync.
	DefaultAudience = "https://discord.liria.me"
	// ClockSkewTolerance handles minor worker/server clock drift (±30s).
	ClockSkewTolerance = 30 * time.Second
	// DefaultMaxTokenLifetime rejects abnormally long-lived OIDC tokens to bound JTI retention.
	DefaultMaxTokenLifetime = 10 * time.Minute
)

var (
	ErrUnauthorizedIssuer   = errors.New("oidc: untrusted or unregistered issuer")
	ErrUnknownService       = errors.New("oidc: unregistered (issuer, subject) service identity")
	ErrInvalidExecution     = errors.New("oidc: execution claim must be deployed")
	ErrTokenReplayed        = errors.New("oidc: token jti already used (replay detected)")
	ErrTokenLifetimeTooLong = errors.New("oidc: token exp exceeds maximum allowed lifetime")
)

var allowedSigningAlgs = []string{
	jwt.SigningMethodRS256.Alg(),
	jwt.SigningMethodRS384.Alg(),
	jwt.SigningMethodRS512.Alg(),
	jwt.SigningMethodES256.Alg(),
	jwt.SigningMethodES384.Alg(),
	jwt.SigningMethodES512.Alg(),
}

// VerifiedIdentity represents an authenticated, production-deployed upstream service.
type VerifiedIdentity struct {
	Service services.ServiceProfile
	Issuer  string
	Subject string
	JTI     string
}

type cloudflareClaims struct {
	Execution string `json:"execution"`
	jwt.RegisteredClaims
}

// Verifier validates Cloudflare Workers OIDC JWTs against a ServiceRegistry,
// JWKS key cache, strict claims (`iss`, `aud`, exact `sub`, `execution=deployed`, ±30s skew),
// and a bounded post-auth JTI replay cache.
type Verifier struct {
	registry         *services.Registry
	audience         string
	jwks             *JWKSCache
	jtiCache         *JTICache
	jtiMinTTL        time.Duration
	maxTokenLifetime time.Duration
	nowFn            func() time.Time
}

// VerifierOption customizes Verifier behavior.
type VerifierOption func(*verifierConfig)

type verifierConfig struct {
	httpClient       *http.Client
	jwksCooldown     time.Duration
	jtiMax           int
	jtiTTL           time.Duration
	maxTokenLifetime time.Duration
	nowFn            func() time.Time
	logger           *slog.Logger
}

// WithHTTPClient sets a custom HTTP client for JWKS fetching.
func WithHTTPClient(client *http.Client) VerifierOption {
	return func(c *verifierConfig) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithJWKSCooldown overrides the unknown-kid refetch cooldown (default 60s).
func WithJWKSCooldown(d time.Duration) VerifierOption {
	return func(c *verifierConfig) {
		if d > 0 {
			c.jwksCooldown = d
		}
	}
}

// WithJTICache overrides JTI cache bounds (default 10,000 entries, 5m minimum TTL).
func WithJTICache(maxEntries int, ttl time.Duration) VerifierOption {
	return func(c *verifierConfig) {
		if maxEntries > 0 {
			c.jtiMax = maxEntries
		}
		if ttl > 0 {
			c.jtiTTL = ttl
		}
	}
}

// WithMaxTokenLifetime overrides the maximum allowed `exp - now` window (default 10m).
func WithMaxTokenLifetime(d time.Duration) VerifierOption {
	return func(c *verifierConfig) {
		if d > 0 {
			c.maxTokenLifetime = d
		}
	}
}

// WithClock overrides time.Now for deterministic tests.
func WithClock(nowFn func() time.Time) VerifierOption {
	return func(c *verifierConfig) {
		if nowFn != nil {
			c.nowFn = nowFn
		}
	}
}

// WithLogger sets a logger for JWKS warnings.
func WithLogger(logger *slog.Logger) VerifierOption {
	return func(c *verifierConfig) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// NewVerifier creates a strict OIDC JWT verifier.
func NewVerifier(registry *services.Registry, audience string, opts ...VerifierOption) *Verifier {
	if strings.TrimSpace(audience) == "" {
		audience = DefaultAudience
	}
	cfg := verifierConfig{
		jwksCooldown:     defaultJWKSRefreshCooldown,
		jtiMax:           10000,
		jtiTTL:           5 * time.Minute,
		maxTokenLifetime: DefaultMaxTokenLifetime,
		nowFn:            time.Now,
		logger:           slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &Verifier{
		registry:         registry,
		audience:         audience,
		jwks:             NewJWKSCache(cfg.httpClient, cfg.jwksCooldown, cfg.nowFn, cfg.logger),
		jtiCache:         NewJTICache(cfg.jtiMax, cfg.jtiTTL, cfg.nowFn),
		jtiMinTTL:        cfg.jtiTTL,
		maxTokenLifetime: cfg.maxTokenLifetime,
		nowFn:            cfg.nowFn,
	}
}

// Verify checks the bearer token signature, strict claims, exact (iss, sub) service lookup,
// and records the `jti` only after cryptographic and claim validation succeed.
func (v *Verifier) Verify(ctx context.Context, bearerToken string) (VerifiedIdentity, error) {
	if v == nil || v.registry == nil {
		return VerifiedIdentity{}, errors.New("oidc: verifier not initialized")
	}
	tokenStr := strings.TrimSpace(bearerToken)
	if tokenStr == "" {
		return VerifiedIdentity{}, errors.New("oidc: empty bearer token")
	}

	// Step 1: Parse unverified payload only to extract `iss` and confirm it is registered
	// before making any outbound JWKS request (prevents SSRF).
	parser := jwt.NewParser(
		jwt.WithValidMethods(allowedSigningAlgs),
		jwt.WithAudience(v.audience),
		jwt.WithLeeway(ClockSkewTolerance),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(v.nowFn),
	)

	var preClaims cloudflareClaims
	unverifiedTok, _, err := parser.ParseUnverified(tokenStr, &preClaims)
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("oidc: malformed token: %w", err)
	}
	issuer := strings.TrimRight(strings.TrimSpace(preClaims.Issuer), "/")
	if issuer == "" || strings.HasSuffix(issuer, "/federated") {
		return VerifiedIdentity{}, ErrUnauthorizedIssuer
	}
	jwksURL, ok := v.registry.JWKSURLForIssuer(issuer)
	if !ok {
		return VerifiedIdentity{}, fmt.Errorf("%w: %s", ErrUnauthorizedIssuer, issuer)
	}

	kidRaw, _ := unverifiedTok.Header["kid"].(string)

	// Step 2: Verify cryptographic signature and standard claims (`aud`, `exp`, `nbf`, ±30s leeway).
	var claims cloudflareClaims
	parsedTok, err := parser.ParseWithClaims(tokenStr, &claims, func(tok *jwt.Token) (any, error) {
		kid, _ := tok.Header["kid"].(string)
		if kid == "" {
			kid = kidRaw
		}
		return v.jwks.GetKey(ctx, issuer, jwksURL, kid)
	})
	if err != nil || !parsedTok.Valid {
		return VerifiedIdentity{}, fmt.Errorf("oidc: token verification failed: %w", err)
	}

	// Step 3: Strict custom claims validation.
	verifiedIssuer := strings.TrimRight(strings.TrimSpace(claims.Issuer), "/")
	if verifiedIssuer != issuer {
		return VerifiedIdentity{}, ErrUnauthorizedIssuer
	}
	if claims.Execution != "deployed" {
		return VerifiedIdentity{}, fmt.Errorf("%w: got %q", ErrInvalidExecution, claims.Execution)
	}
	if strings.TrimSpace(claims.ID) == "" {
		return VerifiedIdentity{}, errors.New("oidc: missing jti claim")
	}
	if claims.ExpiresAt == nil {
		return VerifiedIdentity{}, errors.New("oidc: missing exp claim")
	}
	now := v.nowFn()
	if v.maxTokenLifetime > 0 && claims.ExpiresAt.Time.After(now.Add(v.maxTokenLifetime)) {
		return VerifiedIdentity{}, ErrTokenLifetimeTooLong
	}

	// Exact (issuer, subject) lookup — prefix matching is never performed.
	profile, ok := v.registry.LookupByIdentity(verifiedIssuer, claims.Subject)
	if !ok {
		return VerifiedIdentity{}, fmt.Errorf("%w: (%s, %s)", ErrUnknownService, verifiedIssuer, claims.Subject)
	}

	// Step 4: Record issuer-scoped JTI ONLY after signature and all claims pass to prevent
	// unauthenticated cache pollution, retaining at least until exp + ClockSkewTolerance + 1s.
	jtiKey := verifiedIssuer + "\x00" + claims.ID
	retainUntil := claims.ExpiresAt.Time.Add(ClockSkewTolerance + time.Second)
	if minUntil := now.Add(v.jtiMinTTL); minUntil.After(retainUntil) {
		retainUntil = minUntil
	}
	if !v.jtiCache.CheckAndRecordUntil(jtiKey, retainUntil) {
		return VerifiedIdentity{}, ErrTokenReplayed
	}

	return VerifiedIdentity{
		Service: profile,
		Issuer:  verifiedIssuer,
		Subject: claims.Subject,
		JTI:     claims.ID,
	}, nil
}

// JTICacheLen returns the current number of cached JTIs (useful in diagnostics/tests).
func (v *Verifier) JTICacheLen() int {
	return v.jtiCache.Len()
}
