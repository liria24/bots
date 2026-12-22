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

func TestOIDCJTIWindowCoversClockSkewAndMaxLifetimeAndColdStartBackoff(t *testing.T) {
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
			"keys": []any{ecToJWK("ec-1", &ecKey.PublicKey)},
		})
	}))
	defer srv.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{ecToJWK("ec-1", &ecKey.PublicKey)},
		})
	}))
	defer srv2.Close()

	now := time.Unix(1750000000, 0).UTC()
	reg, err := services.NewRegistry([]services.ServiceProfile{
		{ServiceID: "svc1", DisplayName: "S1", Issuer: srv.URL, Subject: "worker:s1"},
		{ServiceID: "svc2", DisplayName: "S2", Issuer: srv2.URL, Subject: "worker:s2"},
	}, services.WithAllowLocalhostHTTP(true))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	// 1. Cold-start 503 backoff prevents hammering JWKS when no keys are cached yet.
	return503.Store(true)
	verifier := NewVerifier(reg, DefaultAudience,
		WithClock(func() time.Time { return now }),
		WithJTICache(100, 5*time.Minute),
	)
	coldTok := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:s1",
		"execution": "deployed",
		"jti":       "cold-1",
		"exp":       now.Add(5 * time.Minute).Unix(),
	})
	for i := 0; i < 5; i++ {
		if _, err := verifier.Verify(context.Background(), coldTok); err == nil {
			t.Fatal("expected cold-start 503 failure")
		}
	}
	if jwksHits.Load() != 1 {
		t.Fatalf("expected 1 cold-start JWKS attempt within 5s backoff, got %d", jwksHits.Load())
	}

	// Advance 6s -> cold-start backoff expires and succeeds.
	return503.Store(false)
	now = now.Add(6 * time.Second)
	if _, err := verifier.Verify(context.Background(), coldTok); err != nil {
		t.Fatalf("expected Verify success after cold-start recovery, got %v", err)
	}

	// 2. Replay inside [exp, exp + ClockSkewTolerance] MUST still be rejected!
	// coldTok had exp = t0 + 5m; at t0 + 5m + 20s it is still within 30s leeway, yet >5m since issuance!
	now = time.Unix(1750000000, 0).UTC().Add(5*time.Minute + 20*time.Second)
	if _, err := verifier.Verify(context.Background(), coldTok); !errors.Is(err, ErrTokenReplayed) {
		t.Fatalf("expected ErrTokenReplayed during clock-skew leeway window, got %v", err)
	}

	// 3. Same JTI from a different issuer must be isolated (accepted).
	otherIssTok := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv2.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:s2",
		"execution": "deployed",
		"jti":       "cold-1",
		"exp":       now.Add(2 * time.Minute).Unix(),
	})
	if _, err := verifier.Verify(context.Background(), otherIssTok); err != nil {
		t.Fatalf("expected same jti on different issuer to be accepted, got %v", err)
	}

	// 4. Abnormally long exp (> DefaultMaxTokenLifetime) must be rejected.
	longTok := signToken(t, jwt.SigningMethodES256, ecKey, "ec-1", jwt.MapClaims{
		"iss":       srv.URL,
		"aud":       DefaultAudience,
		"sub":       "worker:s1",
		"execution": "deployed",
		"jti":       "long-exp",
		"exp":       now.Add(30 * time.Minute).Unix(),
	})
	if _, err := verifier.Verify(context.Background(), longTok); !errors.Is(err, ErrTokenLifetimeTooLong) {
		t.Fatalf("expected ErrTokenLifetimeTooLong, got %v", err)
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

func TestJWKSCacheRejectsRedirectsAndWeakRSAKeys(t *testing.T) {
	// Redirect must be rejected and caller's http.Client must not be mutated.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	callerClient := &http.Client{Timeout: 5 * time.Second}
	cache := NewJWKSCache(callerClient, time.Minute, time.Now, nil)
	if callerClient.CheckRedirect != nil {
		t.Fatal("NewJWKSCache must not mutate caller http.Client")
	}
	if _, err := cache.GetKey(context.Background(), redirector.URL, redirector.URL, "k1"); err == nil {
		t.Fatal("expected redirect from JWKS endpoint to be rejected")
	}

	// Weak RSA (<2048-bit) modulus and invalid exponents must be rejected.
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseJWKPublicKey(jwkKey{
		Kty: "RSA",
		Kid: "weak",
		N:   base64.RawURLEncoding.EncodeToString(weakKey.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}),
	}); err == nil {
		t.Fatal("expected 1024-bit RSA JWK rejected")
	}

	strongKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	strongN := base64.RawURLEncoding.EncodeToString(strongKey.N.Bytes())
	for _, badE := range [][]byte{{1}, {2}, {4}, {0x01, 0, 0, 0, 0, 0, 0, 0, 1}} {
		if _, err := parseJWKPublicKey(jwkKey{
			Kty: "RSA",
			Kid: "bad-e",
			N:   strongN,
			E:   base64.RawURLEncoding.EncodeToString(badE),
		}); err == nil {
			t.Fatalf("expected invalid RSA exponent %x rejected", badE)
		}
	}
	if _, err := parseJWKPublicKey(jwkKey{
		Kty: "RSA",
		Kid: "good",
		N:   strongN,
		E:   base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}),
	}); err != nil {
		t.Fatalf("expected valid 2048-bit RSA key accepted, got %v", err)
	}
}

func TestJWKSCacheFirstCallerCancelDoesNotPoisonSharedFetch(t *testing.T) {
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	fetchDone := make(chan struct{})
	var fetchCtxErr error
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(fetchStarted)
			<-releaseFetch
		}
		fetchCtxErr = r.Context().Err()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{ecToJWK("ec-1", &ecKey.PublicKey)},
		})
		if hits.Load() == 1 {
			close(fetchDone)
		}
	}))
	defer srv.Close()

	cache := NewJWKSCache(&http.Client{Timeout: 5 * time.Second}, 60*time.Second, time.Now, nil)

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := cache.GetKey(ctx1, srv.URL, srv.URL, "ec-1")
		err1Ch <- err
	}()

	<-fetchStarted
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected first caller to return context.Canceled, got %v", err)
	}

	// Let the detached fetch finish; without context.WithoutCancel, caller1's cancel
	// would abort fetchJWKS and poison the 60s cooldown for caller2.
	close(releaseFetch)
	<-fetchDone

	// Poll briefly for st.keys update right after handler writes response.
	deadline := time.Now().Add(2 * time.Second)
	var err2 error
	for {
		_, err2 = cache.GetKey(context.Background(), srv.URL, srv.URL, "ec-1")
		if err2 == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fetchCtxErr != nil {
		t.Fatalf("expected detached JWKS fetch context to stay live, got %v", fetchCtxErr)
	}
	if err2 != nil {
		t.Fatalf("expected second valid caller to succeed without poisoned cooldown, got %v", err2)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 shared JWKS fetch, got %d", hits.Load())
	}
}
