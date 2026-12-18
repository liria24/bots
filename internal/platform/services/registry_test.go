package services

import "testing"

func TestRegistryValidationAndExactLookup(t *testing.T) {
	reg, err := NewRegistry([]ServiceProfile{
		{
			ServiceID:   "avatio",
			DisplayName: "Avatio",
			Issuer:      "https://oidc.cloudflare.com/accounts/acc123/",
			Subject:     "worker:worker-abc",
			URL:         "https://avatio.me",
		},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	p, ok := reg.LookupByIdentity("https://oidc.cloudflare.com/accounts/acc123", "worker:worker-abc")
	if !ok || p.ServiceID != "avatio" || p.DisplayName != "Avatio" {
		t.Fatalf("expected exact lookup match, got ok=%v profile=%+v", ok, p)
	}

	if jwks, ok := reg.JWKSURLForIssuer("https://oidc.cloudflare.com/accounts/acc123"); !ok ||
		jwks != "https://oidc.cloudflare.com/accounts/acc123/.well-known/jwks.json" {
		t.Fatalf("unexpected default JWKS URL: ok=%v jwks=%s", ok, jwks)
	}

	// Prefix match for preview worker subject must fail.
	if _, ok := reg.LookupByIdentity("https://oidc.cloudflare.com/accounts/acc123", "worker:worker-abc:preview:p1"); ok {
		t.Fatal("expected preview subject not to match production subject")
	}
}

func TestRegistryRejectsFederatedAndWildcards(t *testing.T) {
	cases := []struct {
		name string
		prof ServiceProfile
	}{
		{
			name: "federated issuer",
			prof: ServiceProfile{
				ServiceID: "avatio",
				Issuer:    "https://oidc.cloudflare.com/accounts/acc123/federated",
				Subject:   "worker:abc",
			},
		},
		{
			name: "wildcard subject",
			prof: ServiceProfile{
				ServiceID: "avatio",
				Issuer:    "https://oidc.cloudflare.com/accounts/acc123",
				Subject:   "worker:*",
			},
		},
		{
			name: "insecure http issuer",
			prof: ServiceProfile{
				ServiceID: "avatio",
				Issuer:    "http://oidc.example.com",
				Subject:   "worker:abc",
			},
		},
		{
			name: "bad service id",
			prof: ServiceProfile{
				ServiceID: "Avatio!",
				Issuer:    "https://oidc.cloudflare.com/accounts/acc123",
				Subject:   "worker:abc",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewRegistry([]ServiceProfile{tc.prof}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
