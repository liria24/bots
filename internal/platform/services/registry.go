package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var serviceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ServiceProfile describes a trusted upstream service identity and visual branding
// used by Envelope Stamper and OIDC verification.
type ServiceProfile struct {
	ServiceID     string   `json:"service_id"`
	DisplayName   string   `json:"display_name"`
	Issuer        string   `json:"issuer"`
	Subject       string   `json:"subject"`
	JWKSURL       string   `json:"jwks_url,omitempty"`
	URL           string   `json:"url,omitempty"`
	IconURL       string   `json:"icon_url,omitempty"`
	BrandColor    int      `json:"brand_color,omitempty"`
	WebhookID     string   `json:"webhook_id,omitempty"`
	WebhookToken  string   `json:"webhook_token,omitempty"`
	AllowedTopics []string `json:"allowed_topics,omitempty"`
}

// Registry provides immutable O(1) lookups from verified OIDC (issuer, subject)
// pairs to canonical ServiceProfile entries without prefix matching.
type Registry struct {
	byID       map[string]ServiceProfile
	byIdentity map[identityKey]ServiceProfile
	jwksByIss  map[string]string
}

type identityKey struct {
	issuer  string
	subject string
}

// RegistryOption configures Registry validation behavior.
type RegistryOption func(*registryConfig)

type registryConfig struct {
	allowLocalhostHTTP bool
}

// WithAllowLocalhostHTTP permits http://127.0.0.1 and http://localhost issuers/JWKS URLs (for tests).
func WithAllowLocalhostHTTP(allow bool) RegistryOption {
	return func(c *registryConfig) {
		c.allowLocalhostHTTP = allow
	}
}

// NewRegistry validates and indexes the provided ServiceProfile slice.
func NewRegistry(profiles []ServiceProfile, opts ...RegistryOption) (*Registry, error) {
	cfg := registryConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	reg := &Registry{
		byID:       make(map[string]ServiceProfile, len(profiles)),
		byIdentity: make(map[identityKey]ServiceProfile, len(profiles)),
		jwksByIss:  make(map[string]string, len(profiles)),
	}

	for i, p := range profiles {
		p.ServiceID = strings.TrimSpace(p.ServiceID)
		p.DisplayName = strings.TrimSpace(p.DisplayName)
		p.Issuer = strings.TrimRight(strings.TrimSpace(p.Issuer), "/")
		p.Subject = strings.TrimSpace(p.Subject)
		p.JWKSURL = strings.TrimSpace(p.JWKSURL)
		p.URL = strings.TrimSpace(p.URL)
		p.IconURL = strings.TrimSpace(p.IconURL)

		if !serviceIDPattern.MatchString(p.ServiceID) {
			return nil, fmt.Errorf("services[%d]: invalid service_id %q", i, p.ServiceID)
		}
		if _, dup := reg.byID[p.ServiceID]; dup {
			return nil, fmt.Errorf("services[%d]: duplicate service_id %q", i, p.ServiceID)
		}
		if p.DisplayName == "" {
			p.DisplayName = p.ServiceID
		}
		if p.BrandColor <= 0 || p.BrandColor > 0xFFFFFF {
			p.BrandColor = 0x5865F2
		}

		if err := validateHTTPURL(p.Issuer, cfg.allowLocalhostHTTP); err != nil {
			return nil, fmt.Errorf("services[%d] (%s): invalid issuer: %w", i, p.ServiceID, err)
		}
		if strings.HasSuffix(p.Issuer, "/federated") {
			return nil, fmt.Errorf("services[%d] (%s): issuer must not end with /federated", i, p.ServiceID)
		}

		if p.Subject == "" {
			return nil, fmt.Errorf("services[%d] (%s): subject must not be empty", i, p.ServiceID)
		}
		if strings.ContainsAny(p.Subject, "*?") {
			return nil, fmt.Errorf("services[%d] (%s): subject must be exact without wildcards", i, p.ServiceID)
		}

		if p.JWKSURL == "" {
			p.JWKSURL = p.Issuer + "/.well-known/jwks.json"
		} else if err := validateHTTPURL(p.JWKSURL, cfg.allowLocalhostHTTP); err != nil {
			return nil, fmt.Errorf("services[%d] (%s): invalid jwks_url: %w", i, p.ServiceID, err)
		}

		if p.URL != "" {
			if err := validateHTTPURL(p.URL, cfg.allowLocalhostHTTP); err != nil {
				return nil, fmt.Errorf("services[%d] (%s): invalid url: %w", i, p.ServiceID, err)
			}
		}
		if p.IconURL != "" {
			if err := validateHTTPURL(p.IconURL, cfg.allowLocalhostHTTP); err != nil {
				return nil, fmt.Errorf("services[%d] (%s): invalid icon_url: %w", i, p.ServiceID, err)
			}
		}

		if existingJWKS, ok := reg.jwksByIss[p.Issuer]; ok && existingJWKS != p.JWKSURL {
			return nil, fmt.Errorf("services[%d] (%s): conflicting jwks_url for issuer %s", i, p.ServiceID, p.Issuer)
		}

		key := identityKey{issuer: p.Issuer, subject: p.Subject}
		if _, dup := reg.byIdentity[key]; dup {
			return nil, fmt.Errorf("services[%d] (%s): duplicate (issuer, subject) pair", i, p.ServiceID)
		}

		reg.byID[p.ServiceID] = p
		reg.byIdentity[key] = p
		reg.jwksByIss[p.Issuer] = p.JWKSURL
	}

	return reg, nil
}

// LoadFromJSON parses a JSON array of ServiceProfile records and returns a validated Registry.
func LoadFromJSON(raw []byte, opts ...RegistryOption) (*Registry, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return NewRegistry(nil, opts...)
	}
	var profiles []ServiceProfile
	if err := json.Unmarshal([]byte(trimmed), &profiles); err != nil {
		return nil, fmt.Errorf("parse OIDC services JSON: %w", err)
	}
	return NewRegistry(profiles, opts...)
}

// LookupByIdentity performs an exact (issuer, subject) lookup. Prefix or wildcard matching is never used.
func (r *Registry) LookupByIdentity(issuer, subject string) (ServiceProfile, bool) {
	if r == nil {
		return ServiceProfile{}, false
	}
	p, ok := r.byIdentity[identityKey{issuer: issuer, subject: subject}]
	return p, ok
}

// LookupByID returns the registered ServiceProfile for serviceID.
func (r *Registry) LookupByID(serviceID string) (ServiceProfile, bool) {
	if r == nil {
		return ServiceProfile{}, false
	}
	p, ok := r.byID[serviceID]
	return p, ok
}

// JWKSURLForIssuer returns the configured JWKS endpoint for a trusted issuer.
func (r *Registry) JWKSURLForIssuer(issuer string) (string, bool) {
	if r == nil {
		return "", false
	}
	u, ok := r.jwksByIss[issuer]
	return u, ok
}

// All returns all registered ServiceProfile entries.
func (r *Registry) All() []ServiceProfile {
	if r == nil {
		return nil
	}
	out := make([]ServiceProfile, 0, len(r.byID))
	for _, p := range r.byID {
		out = append(out, p)
	}
	return out
}

func validateHTTPURL(raw string, allowLocalhostHTTP bool) error {
	if raw == "" {
		return errors.New("empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "https":
		if u.Host == "" {
			return errors.New("missing host")
		}
		return nil
	case "http":
		if !allowLocalhostHTTP {
			return errors.New("https is required")
		}
		host := u.Hostname()
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return errors.New("http is only allowed for localhost in tests")
		}
		return nil
	default:
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
}
