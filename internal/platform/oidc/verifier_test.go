package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/liria24/bots/internal/platform/services"
)

func rsaToJWK(kid string, pub *rsa.PublicKey) map[string]any {
	eBytes := []byte{1, 0, 1} // 65537
	if pub.E != 65537 {
		panic("unexpected exponent")
	}
	return map[string]any{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(eBytes),
	}
}

func ecToJWK(kid string, pub *ecdsa.PublicKey) map[string]any {
	byteLen := (pub.Curve.Params().BitSize + 7) / 8
	xPad := make([]byte, byteLen)
	yPad := make([]byte, byteLen)
	xb := pub.X.Bytes()
	yb := pub.Y.Bytes()
	copy(xPad[byteLen-len(xb):], xb)
	copy(yPad[byteLen-len(yb):], yb)
	return map[string]any{
		"kty": "EC",
		"kid": kid,
		"use": "sig",
		"alg": "ES256",
		"crv": "P-256",
		"x":   base64.RawURLEncoding.EncodeToString(xPad),
		"y":   base64.RawURLEncoding.EncodeToString(yPad),
	}
}

func signToken(t *testing.T, method jwt.SigningMethod, key any, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("SignedString: %v", err)
	}
	return signed
}

func TestOIDCVerifierStrictClaimsAndAlgorithms(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ec key: %v", err)
	}

	var return503 atomic.Bool
	var jwksHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jwksHits.Add(1)
		if return503.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{
				rsaToJWK("rsa-1", &rsaKey.PublicKey),
				ecToJWK("ec-1", &ecKey.PublicKey),
			},
		})
	}))
	defer srv.Close()

	now := time.Unix(1750000000, 0).UTC()
	clock := func() time.Time { return now }

	reg, err := services.NewRegistry([]services.ServiceProfile{
		{
			ServiceID:   "avatio",
			DisplayName: "Avatio",
			Issuer:      srv.URL,
			Subject:     "worker:avatio-prod-123",
		},
	}, services.WithAllowLocalhostHTTP(true))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	verifier := NewVerifier(reg, DefaultAudience,
		WithClock(clock),
		WithJWKSCooldown(60*time.Second),
		WithJTICache(3, 5*time.Minute),
	)

	ctx := context.Background()

	// 1. Valid ES256 deployed token.
	esTok := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "deployed",
		"jti":       "jti-1",
		"nbf":       now.Add(-10 * time.Second).Unix(),
		"exp":       now.Add(60 * time.Second).Unix(),
	})
	id, err := verifier.Verify(ctx, esTok)
	if err != nil || id.Service.ServiceID != "avatio" {
		t.Fatalf("expected valid ES256 verification, got id=%+v err=%v", id, err)
	}

	// 2. Replay of same jti must fail.
	if _, err := verifier.Verify(ctx, esTok); !errors.Is(err, ErrTokenReplayed) {
		t.Fatalf("expected ErrTokenReplayed, got %v", err)
	}

	// 3. Valid RS256 token within ±30s clock skew (exp 25s in past, nbf 25s in future).
	rsSkewTok := signToken(t, jwt.SigningMethodRS256, rsaKey, "rsa-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "deployed",
		"jti":       "jti-2",
		"nbf":       now.Add(25 * time.Second).Unix(),
		"exp":       now.Add(-25 * time.Second).Unix(),
	})
	if _, err := verifier.Verify(ctx, rsSkewTok); err != nil {
		t.Fatalf("expected ±25s clock skew accepted, got %v", err)
	}

	// 4. Skew beyond 30s (35s past exp) must fail.
	expiredTok := signToken(t, jwt.SigningMethodRS256, rsaKey, "rsa-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "deployed",
		"jti":       "jti-expired",
		"exp":       now.Add(-35 * time.Second).Unix(),
	})
	if _, err := verifier.Verify(ctx, expiredTok); err == nil {
		t.Fatal("expected >30s expired token rejected")
	}

	// 5. Reject preview execution and prefix-spoofed subject.
	previewTok := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "preview",
		"jti":       "jti-preview",
		"exp":       now.Add(60 * time.Second).Unix(),
	})
	if _, err := verifier.Verify(ctx, previewTok); !errors.Is(err, ErrInvalidExecution) {
		t.Fatalf("expected ErrInvalidExecution, got %v", err)
	}

	prefixSubTok := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123:preview:abc",
		"execution": "deployed",
		"jti":       "jti-prefix-sub",
		"exp":       now.Add(60 * time.Second).Unix(),
	})
	if _, err := verifier.Verify(ctx, prefixSubTok); !errors.Is(err, ErrUnknownService) {
		t.Fatalf("expected ErrUnknownService for prefix spoofed sub, got %v", err)
	}

	// 6. Unauthenticated bad signature must NOT pollute JTI cache!
	badSigTok := signToken(t, jwt.SigningMethodHS256, []byte("secret"), "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "deployed",
		"jti":       "jti-unauth-hs256",
		"exp":       now.Add(60 * time.Second).Unix(),
	})
	beforeLen := verifier.JTICacheLen()
	if _, err := verifier.Verify(ctx, badSigTok); err == nil {
		t.Fatal("expected HS256 token rejected")
	}
	if verifier.JTICacheLen() != beforeLen {
		t.Fatal("invalid token must not insert into JTI cache")
	}

	// 7. HTTP 503 from JWKS must preserve previously cached keys.
	return503.Store(true)
	tokDuring503 := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "deployed",
		"jti":       "jti-during-503",
		"exp":       now.Add(60 * time.Second).Unix(),
	})
	if _, err := verifier.Verify(ctx, tokDuring503); err != nil {
		t.Fatalf("expected cached JWKS key to survive 503, got %v", err)
	}

	// 8. Unknown kid refetch cooldown (60s): flooding unknown kids must NOT spam JWKS server.
	return503.Store(false)
	hitsBeforeFlood := jwksHits.Load()
	for i := 0; i < 10; i++ {
		unknownKidTok := signToken(t, jwt.SigningMethodES256, ecKey, "unknown-kid", jwt.MapClaims{
			"iss":       srv.URL,
			"aud":       DefaultAudience,
			"sub":       "worker:avatio-prod-123",
			"execution": "deployed",
			"jti":       "jti-flood",
			"exp":       now.Add(60 * time.Second).Unix(),
		})
		if _, err := verifier.Verify(ctx, unknownKidTok); err == nil {
			t.Fatal("expected unknown kid failure")
		}
	}
	if delta := jwksHits.Load() - hitsBeforeFlood; delta != 0 {
		t.Fatalf("expected 0 extra JWKS fetches within 60s cooldown, got %d", delta)
	}

	// Advance clock past 60s -> allows 1 forced refresh.
	now = now.Add(61 * time.Second)
	unknownKidTok := signToken(t, jwt.SigningMethodES256, ecKey, "unknown-kid-after", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:avatio-prod-123",
		"execution": "deployed",
		"jti":       "jti-after-cooldown",
		"exp":       now.Add(60 * time.Second).Unix(),
	})
	_, _ = verifier.Verify(ctx, unknownKidTok)
	if delta := jwksHits.Load() - hitsBeforeFlood; delta != 1 {
		t.Fatalf("expected exactly 1 JWKS refetch after cooldown, got %d", delta)
	}
}

func TestJTICacheBoundedCapacityAndExpiry(t *testing.T) {
	now := time.Unix(1750000000, 0).UTC()
	cache := NewJTICache(2, 5*time.Minute, func() time.Time { return now })

	if !cache.CheckAndRecord("a") || !cache.CheckAndRecord("b") {
		t.Fatal("expected initial inserts to succeed")
	}
	if cache.CheckAndRecord("a") {
		t.Fatal("expected replay to fail")
	}
	// Inserting "c" evicts oldest ("a").
	if !cache.CheckAndRecord("c") {
		t.Fatal("expected c to succeed")
	}
	if cache.Len() != 2 {
		t.Fatalf("expected bounded len 2, got %d", cache.Len())
	}
	// Advance past TTL -> "b" and "c" expire.
	now = now.Add(6 * time.Minute)
	if !cache.CheckAndRecord("b") {
		t.Fatal("expected expired b to be accepted again")
	}
}
