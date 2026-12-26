package auth

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Claims are the checked claims of a caller's token.
type Claims struct {
	jwt.RegisteredClaims
	// Groups holds the roles, e.g. qits:system.
	Groups []string `json:"groups"`
	// CredentialType is set by the idp, e.g. for a person's token.
	CredentialType string `json:"credential_type,omitempty"`
	// ContextKind is set by the idp for an agent's or a desk's token.
	ContextKind string `json:"context_kind,omitempty"`
	// ServiceProject is the project, by its slug, that the calling service belongs
	// to. qits-idp puts it only into a service client's own token (qits-5401): it is
	// empty for a person, an agent, a workspace, an exchanged token and a service
	// whose project is not known. It says who asks, and gives no right by itself.
	ServiceProject string `json:"service_project,omitempty"`
	// Act is the RFC 8693 actor claim of a token exchanged for someone, as
	// raw JSON; empty when the token was not exchanged.
	Act json.RawMessage `json:"act,omitempty"`
	// Raw is the token itself, for forwarding.
	Raw string `json:"-"`
}

// HasRole reports whether the token carries role.
func (c *Claims) HasRole(role string) bool { return slices.Contains(c.Groups, role) }

// DynamicClientPrefix starts the subject of a commissioned (dyn-) client.
const DynamicClientPrefix = "dyn-"

// PlainServiceClient reports whether the token is a plain service client's,
// the only caller whose chain headers (X-Qits-Origin-Trace-Id,
// X-Qits-On-Behalf-Of) count, as qits-auth-core's
// ChainRule.isPlainServiceClient has it: qits:system in groups, no
// context_kind (agents, desks), no credential_type (people), no act (a token
// exchanged for someone), and a subject that is not a dyn- client.
func (c *Claims) PlainServiceClient() bool {
	if c == nil || !c.HasRole(RoleSystem) {
		return false
	}
	if c.ContextKind != "" || c.CredentialType != "" || len(c.Act) != 0 {
		return false
	}
	return strings.TrimSpace(c.Subject) != "" && !strings.HasPrefix(c.Subject, DynamicClientPrefix)
}

// Validator checks bearers against the idp's JWKS. It reads the issuer and the
// JWKS address from <idp>/.well-known/openid-configuration on first use, and
// refetches the keys when a token names a key id it does not know.
type Validator struct {
	// IdpURL is the idp base, as IdpURL() returns it.
	IdpURL string
	// Audience defaults to qits-platform.
	Audience string
	// Client defaults to an http.Client with a 10 second timeout.
	Client *http.Client
	// Leeway for exp and nbf; 30 seconds when zero.
	Leeway time.Duration
	// MinRefresh limits JWKS refetches for unknown key ids; 30 seconds when zero.
	MinRefresh time.Duration

	mu        sync.Mutex
	issuer    string
	jwksURI   string
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

// NewValidator returns a Validator for the idp at IdpURL().
func NewValidator() *Validator { return &Validator{IdpURL: IdpURL()} }

// ErrUnauthenticated wraps every reason a bearer is refused.
var ErrUnauthenticated = errors.New("auth: bearer refused")

// Validate checks a raw JWT and returns its claims.
func (v *Validator) Validate(ctx context.Context, raw string) (*Claims, error) {
	if err := v.discover(ctx); err != nil {
		return nil, err
	}
	audience := v.Audience
	if audience == "" {
		audience = Audience
	}
	leeway := v.Leeway
	if leeway == 0 {
		leeway = 30 * time.Second
	}
	claims := &Claims{}
	var unreachable error
	_, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		k, err := v.key(ctx, kid)
		var fe *fetchError
		if errors.As(err, &fe) {
			unreachable = fe
		}
		return k, err
	},
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(leeway),
	)
	if unreachable != nil {
		return nil, unreachable
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnauthenticated, err)
	}
	claims.Raw = raw
	return claims, nil
}

func (v *Validator) client() *http.Client {
	if v.Client != nil {
		return v.Client
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (v *Validator) discover(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.issuer != "" {
		return nil
	}
	if v.IdpURL == "" {
		return ErrNotConfigured
	}
	var doc struct {
		Issuer  string `json:"issuer"`
		JwksURI string `json:"jwks_uri"`
	}
	if err := v.getJSON(ctx, strings.TrimRight(v.IdpURL, "/")+"/.well-known/openid-configuration", &doc); err != nil {
		return err
	}
	if doc.Issuer == "" || doc.JwksURI == "" {
		return fmt.Errorf("auth: the idp's discovery document names no issuer or jwks_uri")
	}
	v.issuer, v.jwksURI = doc.Issuer, doc.JwksURI
	return nil
}

func (v *Validator) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.lookup(kid); ok {
		return k, nil
	}
	minRefresh := v.MinRefresh
	if minRefresh == 0 {
		minRefresh = 30 * time.Second
	}
	if v.keys != nil && time.Since(v.fetchedAt) < minRefresh {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := v.getJSON(ctx, v.jwksURI, &set); err != nil {
		return nil, &fetchError{err}
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	v.keys, v.fetchedAt = keys, time.Now()
	if k, ok := v.lookup(kid); ok {
		return k, nil
	}
	return nil, fmt.Errorf("unknown signing key %q", kid)
}

// lookup finds a key by id; a token without kid matches when the set has one key.
func (v *Validator) lookup(kid string) (*rsa.PublicKey, bool) {
	if kid == "" && len(v.keys) == 1 {
		for _, k := range v.keys {
			return k, true
		}
	}
	k, ok := v.keys[kid]
	return k, ok
}

func (v *Validator) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("auth: GET %s: the address is not usable", redactURL(url))
	}
	req.Header.Set("Accept", "application/json")
	res, err := v.client().Do(req)
	if err != nil {
		return fmt.Errorf("auth: GET %s: %w", redactURL(url), err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("auth: GET %s answered %d", redactURL(url), res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("auth: GET %s: %w", redactURL(url), err)
	}
	return nil
}

// jwtExpiry reads exp from a JWT without checking it. It is used only to know
// when the service's own token needs renewing.
func jwtExpiry(raw string) (time.Time, bool) {
	var claims jwt.RegisteredClaims
	if _, _, err := jwt.NewParser().ParseUnverified(raw, &claims); err != nil || claims.ExpiresAt == nil {
		return time.Time{}, false
	}
	return claims.ExpiresAt.Time, true
}

// fetchError means the keys could not be read: the caller cannot be judged,
// which is not the same as a refused token.
type fetchError struct{ err error }

func (e *fetchError) Error() string { return e.err.Error() }
func (e *fetchError) Unwrap() error { return e.err }
