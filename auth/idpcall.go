package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Defaults of the calls to idp the ingress parts make.
const (
	// DefaultIdpCallTimeout bounds one call, connection included.
	DefaultIdpCallTimeout = 5 * time.Second
	// DefaultIdpRetryWindow is how long a call that did not reach idp is
	// repeated before the caller gets 503: an idp redeploy takes this long.
	DefaultIdpRetryWindow = 45 * time.Second
)

// errIdpUnreachable means idp could not be asked: the network, not a verdict.
// It is answered 503, never 401: git's credential helper erases a stored
// credential on a 401.
var errIdpUnreachable = errors.New("auth: the identity provider could not be reached")

// failureLevel is the level a failure to ask idp is logged at for the request
// whose context is ctx: debug when its caller went away, else level.
func failureLevel(ctx context.Context, err error, level slog.Level) slog.Level {
	if callerGone(ctx, err) {
		return slog.LevelDebug
	}
	return level
}

// errPublicHost means the address of idp, or a redirect from it, names a host
// that serves the public internet (isPublicHost). No credential goes there.
var errPublicHost = errors.New("a public host gets no platform credential")

// refusePublicHosts returns client with every request to a public host
// refused, also one that follows a redirect: a 307 repeats the body, which
// holds a session cookie or a token.
func refusePublicHosts(client *http.Client) *http.Client {
	c := *client
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c.Transport = refusePublic{base}
	return &c
}

type refusePublic struct{ base http.RoundTripper }

func (t refusePublic) RoundTrip(r *http.Request) (*http.Response, error) {
	if isPublicHost(r.URL.Hostname(), "") {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errPublicHost
	}
	return t.base.RoundTrip(r)
}

// idpCaller posts to idp and repeats a call that did not reach it.
type idpCaller struct {
	client *http.Client
	window time.Duration
}

func newIdpCaller(client *http.Client, window time.Duration) idpCaller {
	if client == nil {
		client = &http.Client{Timeout: DefaultIdpCallTimeout}
	}
	if window == 0 {
		window = DefaultIdpRetryWindow
	}
	return idpCaller{client: refusePublicHosts(client), window: window}
}

// post returns idp's status and body, or an error wrapping errIdpUnreachable
// when idp did not answer within the window.
func (c idpCaller) post(ctx context.Context, url, authorization, contentType string, body []byte) (int, []byte, error) {
	deadline := time.Now().Add(c.window)
	backoff := 200 * time.Millisecond
	var failed error // why idp did not answer
	for {
		status, answer, err := c.once(ctx, url, authorization, contentType, body)
		if err == nil {
			return status, answer, nil
		}
		// A caller who leaves while idp is away does not hide that it is.
		if failed == nil || ctx.Err() == nil {
			failed = err
		}
		unreachable := fmt.Errorf("%w: POST %s: %w", errIdpUnreachable, redactURL(url), failed)
		if ctx.Err() != nil || errors.Is(err, errPublicHost) || time.Now().Add(backoff).After(deadline) {
			return 0, nil, unreachable
		}
		select {
		case <-ctx.Done():
			return 0, nil, unreachable
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}

func (c idpCaller) once(ctx context.Context, url, authorization, contentType string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("the address is not usable")
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return res.StatusCode, answer, nil
}

// basicOf is the HTTP Basic value of a client id and secret, or "" when
// either is missing. Sent as the edge sent it: the halves as they are.
func basicOf(c *ClientCredentials) string {
	if c == nil || c.ClientID == "" || c.ClientSecret == "" {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(c.ClientID+":"+c.ClientSecret))
}

// idpBase is the idp's base URL: the explicit one, then the validator's,
// then IdpURL().
func idpBase(explicit string, v *Validator) string {
	for _, u := range []string{explicit, validatorIdp(v), IdpURL()} {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			return u
		}
	}
	return ""
}

func validatorIdp(v *Validator) string {
	if v == nil {
		return ""
	}
	return v.IdpURL
}

// grantCall spends a Basic client id and secret at <base>/token, as the
// caller sent it, with no audience: idp grants the client's own list, and the
// audience is checked on the token. It returns idp's status and, on 200, the
// access token and expires_in ("" when the answer holds none).
func grantCall(ctx context.Context, idp idpCaller, base, credential string) (int, string, any, error) {
	status, body, err := idp.post(ctx, base+"/token", "Basic "+credential,
		"application/x-www-form-urlencoded", []byte("grant_type=client_credentials"))
	if err != nil || status != http.StatusOK {
		return status, "", nil, err
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	_ = json.Unmarshal(body, &answer)
	return status, answer.AccessToken, answer.ExpiresIn, nil
}

// tokenIntrospectCall asks <base>/api/tokens/introspect what an opaque token
// stands for, with this service's own client (own). It returns idp's status
// and, on 200, the JWT and its expiresIn in seconds.
func tokenIntrospectCall(ctx context.Context, idp idpCaller, base, own, token string) (int, string, int64, error) {
	body, _ := json.Marshal(map[string]string{"token": token})
	status, answer, err := idp.post(ctx, base+"/api/tokens/introspect", own, "application/json", body)
	if err != nil || status != http.StatusOK {
		return status, "", 0, err
	}
	var got struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int64  `json:"expiresIn"`
	}
	_ = json.Unmarshal(answer, &got)
	return status, got.AccessToken, got.ExpiresIn, nil
}

// sessionIntrospectCall asks <base>/api/sessions/introspect about a session
// cookie, with this service's own client (own). It returns idp's status and,
// on 200, the session (nil when the answer names nobody usable).
func sessionIntrospectCall(ctx context.Context, idp idpCaller, base, own, cookie string) (int, *Session, error) {
	body, _ := json.Marshal(map[string]string{"token": cookie})
	status, answer, err := idp.post(ctx, base+"/api/sessions/introspect", own, "application/json", body)
	if err != nil || status != http.StatusOK {
		return status, nil, err
	}
	return status, readSession(answer), nil
}
