package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// RenewBefore is how long before its expiry a cached token is replaced.
const RenewBefore = 30 * time.Second

// ClientCredentials mints and caches the service's own bearer. It is safe for
// concurrent use; concurrent callers share one token request.
type ClientCredentials struct {
	// TokenURL is the idp's token endpoint, <idp>/token.
	TokenURL     string
	ClientID     string
	ClientSecret string
	// Audience defaults to qits-platform.
	Audience string
	// Client defaults to an http.Client with a 10 second timeout.
	Client *http.Client
	// Now is the clock; time.Now when nil. For tests.
	Now func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// IdpURL returns QITS_RESOURCE_IDP_URL, or https://idp.qits.$QITS_DOMAIN/idp
// when that is not set. It returns "" when neither is set.
func IdpURL() string {
	if u := strings.TrimSpace(os.Getenv("QITS_RESOURCE_IDP_URL")); u != "" {
		return strings.TrimRight(u, "/")
	}
	if d := strings.TrimSpace(os.Getenv("QITS_DOMAIN")); d != "" {
		return "https://idp.qits." + d + "/idp"
	}
	return ""
}

// ErrNotConfigured means the environment names no idp or no client.
var ErrNotConfigured = errors.New("auth: no idp client configured (QITS_RESOURCE_IDP_URL or QITS_DOMAIN, QITS_RESOURCE_IDP_CLIENT_ID, QITS_RESOURCE_IDP_CLIENT_SECRET)")

// FromEnv builds a ClientCredentials from the deployer's variables. It returns
// ErrNotConfigured when the idp or the client id is missing.
func FromEnv() (*ClientCredentials, error) {
	idp := IdpURL()
	id := strings.TrimSpace(os.Getenv("QITS_RESOURCE_IDP_CLIENT_ID"))
	if idp == "" || id == "" {
		return nil, ErrNotConfigured
	}
	return &ClientCredentials{
		TokenURL:     idp + "/token",
		ClientID:     id,
		ClientSecret: os.Getenv("QITS_RESOURCE_IDP_CLIENT_SECRET"),
	}, nil
}

// Token returns a valid bearer, minting a new one when the cached one is
// missing or within RenewBefore of its expiry.
func (c *ClientCredentials) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Add(RenewBefore).Before(c.expires) {
		return c.token, nil
	}
	token, expires, err := c.mint(ctx)
	if err != nil {
		return "", err
	}
	c.token, c.expires = token, expires
	return token, nil
}

// Invalidate drops the cached token, so the next Token call mints a new one.
// Call it when a server refused the token with 401.
func (c *ClientCredentials) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = ""
}

func (c *ClientCredentials) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

func (c *ClientCredentials) mint(ctx context.Context) (string, time.Time, error) {
	audience := c.Audience
	if audience == "" {
		audience = Audience
	}
	form := url.Values{"grant_type": {"client_credentials"}, "audience": {audience}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: the token address %s is not usable", redactURL(c.TokenURL))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.ClientSecret))

	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	issued := c.now()
	res, err := refusePublicHosts(client).Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: token request to %s: %w", redactURL(c.TokenURL), err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: token response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("auth: token request to %s answered %d%s", redactURL(c.TokenURL), res.StatusCode, oauthError(body))
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("auth: token response from %s holds no access_token", redactURL(c.TokenURL))
	}
	expires := issued.Add(time.Duration(tr.ExpiresIn) * time.Second)
	// The JWT's own exp wins: it is what a resource server checks.
	if exp, ok := jwtExpiry(tr.AccessToken); ok {
		expires = exp
	}
	return tr.AccessToken, expires, nil
}

// oauthError returns ": <error>" from an OAuth error body, and nothing else
// of the body: an error answer is never printed whole.
func oauthError(body []byte) string {
	if code := oauthCode(body); code != "" {
		return ": " + code
	}
	return ""
}

// oauthCode returns the error of an OAuth error body, or "" when the body is
// none.
func oauthCode(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error == "" || len(e.Error) > 64 {
		return ""
	}
	for _, r := range e.Error {
		if !(r == '_' || r >= 'a' && r <= 'z') {
			return ""
		}
	}
	return e.Error
}

// redactURL prints a URL without its user information.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(an address that does not parse)"
	}
	return u.Redacted()
}
