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
	"strconv"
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
	// faultRetryWindow is how long a call idp answers with an error (5xx, 429)
	// is repeated, counted from the first such answer: at most five calls. It
	// is short because an error may be about one credential and last, and
	// because every repeat is more work for an idp in trouble.
	faultRetryWindow = 4 * time.Second
)

// The failures to judge a credential. None is a verdict about it, so all are
// answered 503, never 401: git's credential helper erases a stored credential
// on a 401.
var (
	// errIdpUnreachable: the network, or idp answered 5xx or 429 (idpFault).
	errIdpUnreachable = errors.New("auth: the identity provider could not be reached")
	// errNoVerdict: an answer that neither accepts nor refuses, such as a
	// proxy's 404.
	errNoVerdict = errors.New("auth: the identity provider gave no verdict")
	// errOwnClientRefused: idp refused who asks, not what was asked about.
	errOwnClientRefused = errors.New("auth: the identity provider refused this service's own idp client (QITS_RESOURCE_IDP_CLIENT_ID and _SECRET)")
)

// idpFault is an answer that says idp could not work: 5xx or 429.
type idpFault struct {
	status     int
	retryAfter time.Duration
}

func (f *idpFault) Error() string { return fmt.Sprintf("answered %d", f.status) }

// failureLevel is the level a failure to ask idp is logged at for the request
// whose context is ctx: debug when its caller went away, error when only a
// change to this service's client ends it, else level.
func failureLevel(ctx context.Context, err error, level slog.Level) slog.Level {
	if callerGone(ctx, err) {
		return slog.LevelDebug
	}
	if errors.Is(err, errOwnClientRefused) {
		return slog.LevelError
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
// when idp did not answer within the window, or only with errors (idpFault)
// for faultRetryWindow. An idpFault stays the reason once there was one.
func (c idpCaller) post(ctx context.Context, url, authorization, contentType string, body []byte) (int, []byte, error) {
	deadline := time.Now().Add(c.window)
	backoff := 200 * time.Millisecond
	var failed error // why idp did not answer
	var faultDeadline time.Time
	for {
		status, answer, err := c.once(ctx, url, authorization, contentType, body)
		if err == nil {
			return status, answer, nil
		}
		until, wait := deadline, backoff
		if fault := (*idpFault)(nil); errors.As(err, &fault) {
			if faultDeadline.IsZero() {
				faultDeadline = time.Now().Add(faultRetryWindow)
			}
			if faultDeadline.Before(until) {
				until = faultDeadline
			}
			wait = max(wait, fault.retryAfter)
			failed = err
		} else if failed == nil || faultDeadline.IsZero() && ctx.Err() == nil {
			// A caller who leaves while idp is away does not hide that it is.
			failed = err
		}
		unreachable := fmt.Errorf("%w: POST %s: %w", errIdpUnreachable, redactURL(url), failed)
		if ctx.Err() != nil || errors.Is(err, errPublicHost) || time.Now().Add(wait).After(until) {
			return 0, nil, unreachable
		}
		select {
		case <-ctx.Done():
			return 0, nil, unreachable
		case <-time.After(wait):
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
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
		seconds, _ := strconv.ParseUint(res.Header.Get("Retry-After"), 10, 16)
		return 0, nil, &idpFault{res.StatusCode, time.Duration(seconds) * time.Second}
	}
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

// noVerdict is errNoVerdict with what idp answered, never with its body.
func noVerdict(url string, status int, body []byte) error {
	if status == http.StatusOK {
		return fmt.Errorf("%w: the answer of POST %s holds nothing usable", errNoVerdict, redactURL(url))
	}
	return fmt.Errorf("%w: POST %s answered %d%s", errNoVerdict, redactURL(url), status, oauthError(body))
}

// grantCall spends a Basic client id and secret at <base>/token, as the
// caller sent it, with no audience: idp grants the client's own list, and the
// audience is checked on the token. It returns the access token and
// expires_in. The error is a refusal only when idp answers invalid_client
// (a wrong secret, an unknown client), as 401 or, as RFC 6749 allows, 400.
func grantCall(ctx context.Context, idp idpCaller, base, credential string) (string, any, error) {
	url := base + "/token"
	status, body, err := idp.post(ctx, url, "Basic "+credential,
		"application/x-www-form-urlencoded", []byte("grant_type=client_credentials"))
	if err != nil {
		return "", nil, err
	}
	if (status == http.StatusUnauthorized || status == http.StatusBadRequest) && oauthCode(body) == "invalid_client" {
		return "", nil, refusedBecause("the identity provider refused these credentials")
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	if status == http.StatusOK {
		_ = json.Unmarshal(body, &answer)
	}
	if answer.AccessToken == "" {
		return "", nil, noVerdict(url, status, body)
	}
	return answer.AccessToken, answer.ExpiresIn, nil
}

// introspectCall asks idp at url what value stands for, with this service's
// own client (own), and returns the body of its 200. The error is a refusal
// only for idp's own 404, whose body says not_found: a proxy or a wrong
// address answers 404 too.
func introspectCall(ctx context.Context, idp idpCaller, url, own, value string) ([]byte, error) {
	asked, _ := json.Marshal(map[string]string{"token": value})
	status, body, err := idp.post(ctx, url, own, "application/json", asked)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusOK:
		return body, nil
	case status == http.StatusNotFound && oauthCode(body) == "not_found":
		return nil, refusedBecause("the identity provider refused this token")
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return nil, fmt.Errorf("%w: POST %s answered %d%s", errOwnClientRefused, redactURL(url), status, oauthError(body))
	}
	return nil, noVerdict(url, status, body)
}

// tokenIntrospectCall asks <base>/api/tokens/introspect about an opaque token
// and returns the JWT it stands for and its expiresIn in seconds.
func tokenIntrospectCall(ctx context.Context, idp idpCaller, base, own, token string) (string, int64, error) {
	url := base + "/api/tokens/introspect"
	body, err := introspectCall(ctx, idp, url, own, token)
	if err != nil {
		return "", 0, err
	}
	var got struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int64  `json:"expiresIn"`
	}
	_ = json.Unmarshal(body, &got)
	if got.AccessToken == "" {
		return "", 0, noVerdict(url, http.StatusOK, nil)
	}
	return got.AccessToken, got.ExpiresIn, nil
}

// sessionIntrospectCall asks <base>/api/sessions/introspect about a session
// cookie and returns the session.
func sessionIntrospectCall(ctx context.Context, idp idpCaller, base, own, cookie string) (*Session, error) {
	url := base + "/api/sessions/introspect"
	body, err := introspectCall(ctx, idp, url, own, cookie)
	if err != nil {
		return nil, err
	}
	s := readSession(body)
	if s == nil {
		return nil, noVerdict(url, http.StatusOK, nil)
	}
	return s, nil
}
