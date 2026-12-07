// Package toggles reads feature toggles from qits-toggles.
//
// Client.Bool asks GET /toggles/api/toggle/{slug}/boolean with the service's
// own bearer and keeps each answer for a short time (5 s by default). An error
// is never turned into a value: Bool returns it, and BoolOr takes the fallback
// from the caller and logs that it used it.
//
// qits-toggles freezes the first answer per origin trace id, so every hop of a
// call chain sees the same value. The chain reaches qits-toggles through the
// client's transport: pass qits-integrations-golib's httpx.NewClient(nil) as
// Options.HTTP, which sends traceparent, X-Qits-Origin-Trace-Id and
// X-Qits-On-Behalf-Of.
package toggles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// EnvURL names the qits-toggles origin. Without it the client uses
// https://toggles.qits.$QITS_DOMAIN.
const EnvURL = "QITS_TOGGLES_URL"

// Defaults.
const (
	DefaultCacheFor = 5 * time.Second
	DefaultTimeout  = 2 * time.Second
)

// ErrUndeclared is returned when qits-toggles declares no toggle with the slug (400).
var ErrUndeclared = errors.New("toggles: no toggle is declared with this slug")

// TokenSource gives the service's own bearer. auth.ClientCredentials is one.
// When it also has Invalidate(), a 401 drops the token and the call is tried
// once more.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// headerOnBehalfOf is httpx's header of whom the chain acts for.
const headerOnBehalfOf = "X-Qits-On-Behalf-Of"

type invalidator interface{ Invalidate() }

// Options configure New.
type Options struct {
	// URL is qits-toggles' origin: scheme, host and port, no path.
	// Default: QITS_TOGGLES_URL, else https://toggles.qits.$QITS_DOMAIN.
	URL string
	// Tokens gives the bearer for every call. Required.
	Tokens TokenSource
	// HTTP makes the calls. In a service: httpx.NewClient(nil), which sends
	// the chain headers. Default: a plain client. The client uses a copy that
	// drops the bearer on a redirect to another host.
	HTTP *http.Client
	// AllowedHosts are further origins that may get the bearer (tests, wire
	// aliases). https under qits.$QITS_DOMAIN always may.
	AllowedHosts []string
	// OnBehalfOf reads whom the call chain acts for. The client sends it as
	// X-Qits-On-Behalf-Of itself, so the request and the cache key always
	// hold the same subject. Without it, a call with no trace id is not
	// cached. With qits-integrations-golib:
	// func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf }
	OnBehalfOf func(ctx context.Context) string
	// CacheFor is how long an answer is kept. 0: DefaultCacheFor. Negative: no cache.
	CacheFor time.Duration
	// Timeout bounds one call, the retry after a 401 included. 0: DefaultTimeout.
	Timeout time.Duration
	// Logger takes BoolOr's warnings. Default: slog.Default().
	Logger *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// Client reads toggles. Create it with New; it is safe for concurrent use.
type Client struct {
	base  string
	opts  Options
	http  *http.Client
	mu    sync.Mutex
	cache map[cacheKey]cached

	warnMu   sync.Mutex
	lastWarn time.Time
}

// cacheKey is what an answer is kept under.
//
// The slug alone is not enough. qits-toggles decides per call chain: it
// freezes the first answer for the chain's origin trace id, and a USER rule
// decides by whom the chain acts for. An answer kept by slug alone would give
// one chain the answer of another, so the hops of one chain could disagree,
// and one user could get another user's value. So the key also holds the
// trace id (the hops of one request share it, and with it the origin the
// transport sends) and the on-behalf-of subject the request carries.
//
// Fail closed: with neither a trace id nor a subject, the answer is not
// kept, because nothing tells one caller from the next. The subject comes
// from Options.OnBehalfOf, which is also what the client sends.
type cacheKey struct{ slug, trace, onBehalfOf string }

type cached struct {
	value bool
	until time.Time
}

// maxEntries bounds the cache. Keys hold trace ids, so they do not repeat
// for long; past this size the expired entries go, and then all of them.
const maxEntries = 4096

// New checks opts and returns a Client. It is an error when there is no
// address, no token source, or an address the bearer may not go to.
func New(opts Options) (*Client, error) {
	if opts.Tokens == nil {
		return nil, errors.New("toggles: Options.Tokens is required: every call carries the service's own bearer")
	}
	raw := strings.TrimSpace(opts.URL)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(EnvURL))
	}
	if raw == "" {
		domain := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
		if domain == "" {
			return nil, errors.New("toggles: neither " + EnvURL + " nor QITS_DOMAIN is set, so there is no qits-toggles address")
		}
		raw = "https://toggles.qits." + domain
	}
	base, err := origin(raw)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(base)
	if !BearerAllowed(u, "", opts.AllowedHosts) {
		return nil, fmt.Errorf("toggles: the bearer may not go to %s; use https under qits.$QITS_DOMAIN or name it in AllowedHosts", base)
	}
	if opts.CacheFor == 0 {
		opts.CacheFor = DefaultCacheFor
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	hc := &http.Client{}
	if opts.HTTP != nil {
		copied := *opts.HTTP
		hc = &copied
	}
	hc.CheckRedirect = keepBearerOnRedirect("", opts.AllowedHosts)
	return &Client{base: base, opts: opts, http: hc, cache: map[cacheKey]cached{}}, nil
}

// origin checks the address and returns it without a trailing slash. An error
// names the scheme and host only.
func origin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("toggles: the qits-toggles address is not a URL")
	}
	if u.User != nil {
		return "", errors.New("toggles: the qits-toggles address must not carry credentials")
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return "", errors.New("toggles: the qits-toggles address needs http or https and a host")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("toggles: the qits-toggles address %s://%s must be an origin with no path; the client adds /toggles/api itself", u.Scheme, u.Host)
	}
	return u.Scheme + "://" + u.Host, nil
}

// Bool is the toggle's value for the call chain on ctx. It returns an error
// when qits-toggles cannot be reached, refuses, or declares no such toggle
// (ErrUndeclared). Errors are not cached.
func (c *Client) Bool(ctx context.Context, slug string) (bool, error) {
	if err := checkSlug(slug); err != nil {
		return false, err
	}
	key := cacheKey{slug: slug, trace: traceID(ctx)}
	if c.opts.OnBehalfOf != nil {
		key.onBehalfOf = strings.TrimSpace(c.opts.OnBehalfOf(ctx))
	}
	keep := key.trace != "" || key.onBehalfOf != ""
	if keep {
		if v, ok := c.cached(key); ok {
			return v, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	v, err := ask(ctx, c.http, c.base, c.opts.Tokens, slug, key.onBehalfOf)
	if err != nil {
		return false, err
	}
	if keep {
		c.store(key, v)
	}
	return v, nil
}

// BoolOr is Bool with fallback for every error. It logs a warning (at most
// once a minute) when it answers the fallback, so a lost qits-toggles is seen.
func (c *Client) BoolOr(ctx context.Context, slug string, fallback bool) bool {
	v, err := c.Bool(ctx, slug)
	if err != nil {
		c.warn("toggle read failed; using the fallback", "slug", slug, "fallback", fallback, "error", err)
		return fallback
	}
	return v
}

func (c *Client) cached(k cacheKey) (bool, bool) {
	if c.opts.CacheFor < 0 {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[k]
	if !ok || !c.opts.Now().Before(e.until) {
		return false, false
	}
	return e.value, true
}

func (c *Client) store(k cacheKey, v bool) {
	if c.opts.CacheFor < 0 {
		return
	}
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= maxEntries {
		for key, e := range c.cache {
			if !now.Before(e.until) {
				delete(c.cache, key)
			}
		}
		if len(c.cache) >= maxEntries {
			clear(c.cache)
		}
	}
	c.cache[k] = cached{value: v, until: now.Add(c.opts.CacheFor)}
}

func (c *Client) warn(msg string, args ...any) {
	now := c.opts.Now()
	c.warnMu.Lock()
	skip := !c.lastWarn.IsZero() && now.Sub(c.lastWarn) < time.Minute
	if !skip {
		c.lastWarn = now
	}
	c.warnMu.Unlock()
	if !skip {
		c.opts.Logger.Warn(msg, args...)
	}
}

// traceID is the trace id on ctx, "" without one.
func traceID(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.TraceID().IsValid() {
		return ""
	}
	return sc.TraceID().String()
}

// checkSlug refuses what cannot be a slug in the path.
func checkSlug(slug string) error {
	if strings.TrimSpace(slug) == "" {
		return errors.New("toggles: the slug is empty")
	}
	if strings.ContainsAny(slug, "/?#%") || slug == "." || slug == ".." {
		return fmt.Errorf("toggles: %q is not a slug", slug)
	}
	return nil
}

// ask makes the call: GET <base>/toggles/api/toggle/<slug>/boolean with the
// bearer, once more after a 401 when the token source can drop its token.
// onBehalfOf, when set, is sent as X-Qits-On-Behalf-Of; a transport that adds
// the platform headers does not overwrite it.
func ask(ctx context.Context, client *http.Client, base string, tokens TokenSource, slug, onBehalfOf string) (bool, error) {
	u := base + "/toggles/api/toggle/" + url.PathEscape(slug) + "/boolean"
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return false, fmt.Errorf("toggles: the address of %s is not usable", slug)
		}
		tok, err := tokens.Token(ctx)
		if err != nil {
			return false, fmt.Errorf("toggles: no bearer to read %s: %w", slug, err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		if onBehalfOf != "" {
			req.Header.Set(headerOnBehalfOf, onBehalfOf)
		}
		res, err := client.Do(req)
		if err != nil {
			// url.Error names the URL, which holds no secret here.
			return false, fmt.Errorf("toggles: read %s: %w", slug, err)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			if inv, ok := tokens.(invalidator); ok {
				inv.Invalidate()
				continue
			}
		}
		switch {
		case err != nil:
			return false, fmt.Errorf("toggles: read %s: %w", slug, err)
		case res.StatusCode == http.StatusBadRequest:
			return false, fmt.Errorf("%w: %s", ErrUndeclared, slug)
		case res.StatusCode != http.StatusOK:
			return false, fmt.Errorf("toggles: qits-toggles answered %d for %s", res.StatusCode, slug)
		}
		switch strings.TrimSpace(string(body)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("toggles: the answer for %s is not true or false", slug)
	}
}
