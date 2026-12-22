package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	defaultJWKSRefreshCooldown = 60 * time.Second
	defaultColdStartBackoff    = 5 * time.Second
	defaultJWKSFetchTimeout    = 5 * time.Second
	maxJWKSResponseBytes       = 1 << 20 // 1 MiB
)

type jwksDoc struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	// RSA fields
	N string `json:"n"`
	E string `json:"e"`
	// EC fields
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type issuerJWKSState struct {
	mu              sync.RWMutex
	keys            map[string]crypto.PublicKey
	lastFetch       time.Time
	lastForcedFetch time.Time
}

// JWKSCache caches per-issuer public keys, keeps previously cached keys during HTTP 503/errors,
// and enforces a minimum 60s cooldown on unknown-kid refetches to prevent kid-flood DoS.
type JWKSCache struct {
	httpClient      *http.Client
	refreshCooldown time.Duration
	nowFn           func() time.Time
	logger          *slog.Logger
	sf              singleflight.Group

	mu      sync.RWMutex
	issuers map[string]*issuerJWKSState
}

// NewJWKSCache constructs a JWKSCache.
func NewJWKSCache(client *http.Client, cooldown time.Duration, nowFn func() time.Time, logger *slog.Logger) *JWKSCache {
	if client == nil {
		client = &http.Client{Timeout: defaultJWKSFetchTimeout}
	} else {
		copied := *client
		client = &copied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("oidc: jwks redirects are not allowed")
	}
	if cooldown <= 0 {
		cooldown = defaultJWKSRefreshCooldown
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &JWKSCache{
		httpClient:      client,
		refreshCooldown: cooldown,
		nowFn:           nowFn,
		logger:          logger,
		issuers:         make(map[string]*issuerJWKSState),
	}
}

func (c *JWKSCache) stateFor(issuer string) *issuerJWKSState {
	c.mu.RLock()
	st, ok := c.issuers[issuer]
	c.mu.RUnlock()
	if ok {
		return st
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok = c.issuers[issuer]; ok {
		return st
	}
	st = &issuerJWKSState{keys: make(map[string]crypto.PublicKey)}
	c.issuers[issuer] = st
	return st
}

// GetKey resolves the public key for (issuer, kid) from the given jwksURL.
func (c *JWKSCache) GetKey(ctx context.Context, issuer, jwksURL, kid string) (crypto.PublicKey, error) {
	if kid == "" {
		return nil, errors.New("oidc: missing kid in token header")
	}
	st := c.stateFor(issuer)

	st.mu.RLock()
	if key, ok := st.keys[kid]; ok {
		st.mu.RUnlock()
		return key, nil
	}
	hasKeys := len(st.keys) > 0
	lastForced := st.lastForcedFetch
	st.mu.RUnlock()

	now := c.nowFn()
	// Cooldown prevents an attacker from triggering JWKS HTTP floods via random unknown kids,
	// and cold-start backoff limits retries while an upstream JWKS endpoint is returning 503.
	if cooldown := c.effectiveCooldown(hasKeys); cooldown > 0 && !lastForced.IsZero() && now.Sub(lastForced) < cooldown {
		return nil, fmt.Errorf("oidc: unknown kid %q (jwks refresh cooldown active)", kid)
	}

	ch := c.sf.DoChan(issuer, func() (any, error) {
		st.mu.Lock()
		// Re-check inside singleflight in case another caller just refreshed.
		if _, ok := st.keys[kid]; ok {
			st.mu.Unlock()
			return nil, nil
		}
		nowInner := c.nowFn()
		innerHasKeys := len(st.keys) > 0
		if cooldown := c.effectiveCooldown(innerHasKeys); cooldown > 0 && !st.lastForcedFetch.IsZero() && nowInner.Sub(st.lastForcedFetch) < cooldown {
			st.mu.Unlock()
			return nil, fmt.Errorf("oidc: unknown kid %q (jwks refresh cooldown active)", kid)
		}
		// Mark forced attempt timestamp before fetching so repeated bad kids/503s respect cooldown.
		st.lastForcedFetch = nowInner
		st.mu.Unlock()

		// Detach from first caller's request ctx so an early abort cannot poison the 60s cooldown for other callers.
		fetchCtx, fetchCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultJWKSFetchTimeout)
		defer fetchCancel()
		keys, fetchErr := c.fetchJWKS(fetchCtx, jwksURL)
		if fetchErr != nil {
			// Retain existing cached keys on HTTP 503 or transient fetch error!
			c.logger.Warn("jwks fetch failed; retaining cached keys",
				slog.String("issuer", issuer),
				slog.String("jwks_url", jwksURL),
				slog.Any("err", fetchErr),
			)
			return nil, fetchErr
		}

		st.mu.Lock()
		st.keys = keys
		st.lastFetch = c.nowFn()
		st.mu.Unlock()
		return nil, nil
	})

	var err error
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		err = res.Err
	}

	st.mu.RLock()
	key, ok := st.keys[kid]
	st.mu.RUnlock()
	if ok {
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("oidc: key %q not found in jwks for %s", kid, issuer)
}

func (c *JWKSCache) effectiveCooldown(hasKeys bool) time.Duration {
	if hasKeys {
		return c.refreshCooldown
	}
	if c.refreshCooldown < defaultColdStartBackoff {
		return c.refreshCooldown
	}
	return defaultColdStartBackoff
}

func (c *JWKSCache) fetchJWKS(ctx context.Context, jwksURL string) (map[string]crypto.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("oidc: build jwks request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: fetch jwks: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: jwks endpoint returned HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("oidc: read jwks body: %w", err)
	}
	if len(raw) > maxJWKSResponseBytes {
		return nil, errors.New("oidc: jwks response exceeded 1 MiB limit")
	}

	var doc jwksDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("oidc: decode jwks json: %w", err)
	}

	parsed := make(map[string]crypto.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kid == "" {
			continue
		}
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := parseJWKPublicKey(k)
		if err != nil {
			c.logger.Warn("skipping unsupported jwk key",
				slog.String("kid", k.Kid),
				slog.String("kty", k.Kty),
				slog.Any("err", err),
			)
			continue
		}
		parsed[k.Kid] = pub
	}
	if len(parsed) == 0 {
		return nil, errors.New("oidc: jwks contained no usable signing keys")
	}
	return parsed, nil
}

func parseJWKPublicKey(k jwkKey) (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(nBytes) == 0 {
			return nil, errors.New("invalid RSA modulus n")
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(eBytes) == 0 {
			return nil, errors.New("invalid RSA exponent e")
		}
		n := new(big.Int).SetBytes(nBytes)
		if n.BitLen() < 2048 {
			return nil, errors.New("RSA modulus must be at least 2048 bits")
		}
		eBig := new(big.Int).SetBytes(eBytes)
		if !eBig.IsInt64() {
			return nil, errors.New("invalid RSA exponent value")
		}
		e64 := eBig.Int64()
		if e64 < 3 || e64%2 == 0 || e64 > math.MaxInt {
			return nil, errors.New("invalid RSA exponent value")
		}
		return &rsa.PublicKey{N: n, E: int(e64)}, nil

	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported EC curve %q", k.Crv)
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(xBytes) == 0 {
			return nil, errors.New("invalid EC coordinate x")
		}
		yBytes, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil || len(yBytes) == 0 {
			return nil, errors.New("invalid EC coordinate y")
		}
		x := new(big.Int).SetBytes(xBytes)
		y := new(big.Int).SetBytes(yBytes)
		if !curve.IsOnCurve(x, y) {
			return nil, errors.New("EC point is not on curve")
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil

	default:
		return nil, fmt.Errorf("unsupported kty %q", k.Kty)
	}
}
