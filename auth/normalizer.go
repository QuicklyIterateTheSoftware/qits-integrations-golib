package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// TokenPrefix starts every opaque platform token (qits_tok_…). A JWT starts
// "eyJ", so the two never meet.
const TokenPrefix = "qits_tok_"

// The bearer subprotocol a browser WebSocket offers: ['qits.bearer', <token>].
const (
	WebSocketBearerMarker = "qits.bearer"
	webSocketProtocol     = "Sec-WebSocket-Protocol"
)

// Defaults of the Normalizer's caches.
const (
	DefaultBasicTTL  = 300 * time.Second
	DefaultTokenTTL  = 15 * time.Second
	DefaultCacheSize = 1024
	// tokenMargin retires a cached JWT this long before its exp: it is
	// checked again one hop further in, against another clock.
	tokenMargin = 60 * time.Second
)

// Normalizer is the credential check the platform edge made, done by the
// service itself (qits-3260). It accepts every credential a platform client
// sends and hands the handler a plain "Authorization: Bearer <JWT>", so the
// service's own checks (Validator.Middleware, roles) stay as they are:
//
//   - Bearer JWT: checked offline against the idp's keys.
//   - Basic "oauth2:<JWT>" (git): the JWT, checked offline.
//   - Bearer qits_tok_…, or Basic with a qits_tok_… password (any user):
//     introspected at <idp>/api/tokens/introspect with this service's own idp
//     client. idp's answer, a refusal too, is cached for TokenTTL.
//   - Basic client id and secret (maven, npm, git, docker): spent at
//     <idp>/token with a client_credentials grant. An acceptance is cached
//     for BasicTTL by a SHA-256 of the credential; a refusal is not cached.
//
// Only the qits-platform audience is accepted. A refused credential gets 401
// with a Bearer and a Basic challenge. Only idp's own refusal counts: 404
// not_found for a token, invalid_client for a client. Anything else gets 503
// with Retry-After, never 401: idp out of reach (repeated for RetryWindow), an
// idp that answers 5xx or 429 (repeated for 4 s at most), a refusal of this
// service's own client, and an answer that is not idp's. A request with no credential gets 401, except on
// HealthPaths (exact), AnonymousPaths (prefixes) and pages a SessionGate
// admitted. A path with an encoded slash or a dot segment is never anonymous.
//
// It also takes a bearer from a WebSocket's Sec-WebSocket-Protocol offer
// (['qits.bearer', token]) from a loopback page, a private platform page, or
// (when AllowPrivateSubdomainsWebSocketBearer is set) a private sibling
// project subdomain page (403 from any other page), and removes every inbound
// X-Qits-* header unless the caller presented a JWT bearer with qits:system.
//
// Use one Normalizer per service; its caches are shared by DockerRealm.
type Normalizer struct {
	// Validator checks every JWT, presented or minted. Required.
	Validator *Validator
	// Client is this service's own idp client (FromEnv). Its id and secret
	// authenticate the introspection of qits_tok_ tokens; without it every
	// such token is refused.
	Client *ClientCredentials
	// IdpURL defaults to Validator.IdpURL, then IdpURL().
	IdpURL string
	// Domain anchors the WebSocket origin check; QITS_DOMAIN when empty.
	Domain string
	// AllowPrivateSubdomainsWebSocketBearer admits browser WebSocket upgrades
	// offering the qits.bearer subprotocol from private sibling project origins
	// (<project>.<domain> and <app>.<project>.<domain>, excluding public,
	// nodes, node and qits). Default false.
	AllowPrivateSubdomainsWebSocketBearer bool
	// Realm makes a 401 name the docker token realm https://<host>/token.
	// Set it when the service serves DockerRealm.
	Realm bool
	// AnonymousPaths are path prefixes a request with no credential may
	// reach (the path itself or below it, on segment boundaries). A
	// credential that is presented is always checked.
	AnonymousPaths []string
	// HealthPaths are paths that are anonymous on an exact match, such as
	// /myapp/q/health/ready. None by default: nothing is anonymous that the
	// service did not name.
	HealthPaths []string
	// BasicTTL, TokenTTL and CacheSize default to DefaultBasicTTL,
	// DefaultTokenTTL and DefaultCacheSize.
	BasicTTL, TokenTTL time.Duration
	CacheSize          int
	// HTTPClient makes the idp calls; a 5 s timeout when nil.
	HTTPClient *http.Client
	// RetryWindow defaults to DefaultIdpRetryWindow.
	RetryWindow time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Log defaults to slog.Default().
	Log *slog.Logger

	once   sync.Once
	basics *lru[accepted]
	tokens *lru[introspected]
	idp    idpCaller
}

// accepted is a Basic credential idp accepted: the JWT it bought.
type accepted struct {
	jwt    string
	claims *Claims
	until  time.Time
}

// introspected is idp's answer about one token: its JWT, or a refusal.
type introspected struct {
	jwt     string
	claims  *Claims
	expires time.Time // the JWT's own exp
	until   time.Time
	refusal string
}

// refusal is a verdict about a credential: 401.
type refusal struct{ reason string }

func (r *refusal) Error() string { return r.reason }

func refusedBecause(reason string) error { return &refusal{reason} }

func (n *Normalizer) init() { n.once.Do(n.setUp) }

func (n *Normalizer) setUp() {
	if n.Validator == nil {
		panic("auth: a Normalizer needs a Validator")
	}
	n.basics = newLRU[accepted](n.CacheSize)
	n.tokens = newLRU[introspected](n.CacheSize)
	n.idp = newIdpCaller(n.HTTPClient, n.RetryWindow)
	if basicOf(n.Client) == "" {
		n.log().Warn("this service has no idp client of its own (QITS_RESOURCE_IDP_CLIENT_ID and _SECRET), so every qits_tok_ token is refused without asking the idp")
	}
}

func (n *Normalizer) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *Normalizer) log() *slog.Logger {
	if n.Log != nil {
		return n.Log
	}
	return slog.Default()
}

func (n *Normalizer) base() string { return idpBase(n.IdpURL, n.Validator) }

// Middleware normalises the credential as described on Normalizer. Wiring it
// without a Validator panics: a service with no credential check must not
// start.
func (n *Normalizer) Middleware(next http.Handler) http.Handler {
	n.init()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUpgrade(r) && offersBearer(r.Header) {
			origin := r.Header.Get("Origin")
			admitted := isLoopback(origin) || admitsOrigin(origin, n.Domain) ||
				(n.AllowPrivateSubdomainsWebSocketBearer && admitsPrivateSubdomainOrigin(origin, n.Domain))
			if !admitted {
				http.Error(w, "The "+WebSocketBearerMarker+" subprotocol is accepted from a loopback page or a page under the platform domain only.", http.StatusForbidden)
				return
			}
			if !moveToAuthorization(r.Header) {
				n.challenge(w, r, "no bearer token after "+WebSocketBearerMarker)
				return
			}
		}
		presented := r.Header.Get("Authorization")
		if !carriesCredential(presented) {
			stripQitsHeaders(r.Header)
			if n.anonymous(r) {
				next.ServeHTTP(w, r)
				return
			}
			n.challenge(w, r, noBearer)
			return
		}
		jwt, claims, err := n.Check(r.Context(), presented)
		var refused *refusal
		switch {
		case errors.As(err, &refused):
			n.challenge(w, r, refused.reason)
			return
		case err != nil:
			n.log().Log(r.Context(), failureLevel(r.Context(), err, slog.LevelWarn), "a credential could not be checked; answered 503", "path", r.URL.Path, "error", err)
			unavailable(w)
			return
		}
		r.Header.Set("Authorization", "Bearer "+jwt)
		if !(isBearerJWT(presented) && claims.HasRole(RoleSystem)) {
			stripQitsHeaders(r.Header)
		}
		next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), claims)))
	})
}

func (n *Normalizer) anonymous(r *http.Request) bool {
	if SessionFrom(r.Context()) != nil {
		return true
	}
	p, ok := cleanPath(r.URL)
	if !ok {
		// An encoded slash or a dot segment is never anonymous: a router
		// further in may read it as another path.
		return false
	}
	for _, h := range n.HealthPaths {
		if p == h {
			return true
		}
	}
	for _, a := range n.AnonymousPaths {
		a = strings.TrimRight(a, "/")
		if a != "" && (p == a || strings.HasPrefix(p, a+"/")) {
			return true
		}
	}
	return false
}

// Check judges one Authorization value and returns the JWT it stands for and
// its claims. A refused credential is an error for which IsRefusal is true;
// any other error means idp gave no verdict about it.
func (n *Normalizer) Check(ctx context.Context, authorization string) (string, *Claims, error) {
	n.init()
	scheme, value, _ := strings.Cut(strings.TrimSpace(authorization), " ")
	value = strings.TrimSpace(value)
	switch strings.ToLower(scheme) {
	case "basic":
		if tok := tokenFromBasic(value); tok != "" {
			return n.checkToken(ctx, tok)
		}
		if jwt := oauth2Token(value); jwt != "" {
			return n.checkJWT(ctx, jwt)
		}
		return n.checkBasic(ctx, value)
	case "bearer":
		if isToken(value) {
			return n.checkToken(ctx, value)
		}
		return n.checkJWT(ctx, value)
	}
	return "", nil, refusedBecause(noBearer)
}

// IsRefusal reports whether err from Check is a verdict about the credential.
func IsRefusal(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

func (n *Normalizer) checkJWT(ctx context.Context, jwt string) (string, *Claims, error) {
	claims, err := n.Validator.Validate(ctx, jwt)
	if errors.Is(err, ErrUnauthenticated) {
		return "", nil, refusedBecause("the token is not valid")
	}
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", errIdpUnreachable, err)
	}
	return jwt, claims, nil
}

func (n *Normalizer) checkBasic(ctx context.Context, credential string) (string, *Claims, error) {
	if !isClientCredentials(credential) {
		// Nothing to ask idp: asking would hold the caller for the whole
		// retry window while idp is away.
		return "", nil, refusedBecause("the credential is not a client id and a secret")
	}
	key := fingerprint(credential)
	if known, ok := n.basics.get(key); ok {
		if n.now().Before(known.until) {
			return known.jwt, known.claims, nil
		}
		n.basics.remove(key)
	}
	issued, _, err := grantCall(ctx, n.idp, n.base(), credential)
	if err != nil {
		// A refusal is not cached: a rotated secret must work the moment it
		// is right.
		return "", nil, err
	}
	jwt, claims, err := n.checkJWT(ctx, issued)
	if err != nil {
		return "", nil, err
	}
	n.basics.put(key, accepted{jwt, claims, believeUntil(n.now(), n.ttl(n.BasicTTL, DefaultBasicTTL), expiryOf(claims))})
	return jwt, claims, nil
}

func (n *Normalizer) checkToken(ctx context.Context, token string) (string, *Claims, error) {
	known, err := n.introspectToken(ctx, token)
	if err != nil {
		return "", nil, err
	}
	if known.refusal != "" {
		return "", nil, refusedBecause(known.refusal)
	}
	return known.jwt, known.claims, nil
}

// introspectToken asks idp what a token stands for, cached. idp's refusal is
// cached as long as an acceptance: a token is never fixed in place, and a
// revoked one left in a CI config would otherwise cost an idp call per
// request. A 200 whose JWT does not hold up is refused and not cached. An
// error is no verdict and is not cached either.
func (n *Normalizer) introspectToken(ctx context.Context, token string) (introspected, error) {
	key := fingerprint(token)
	if known, ok := n.tokens.get(key); ok {
		if n.now().Before(known.until) {
			return known, nil
		}
		n.tokens.remove(key)
	}
	own := basicOf(n.Client)
	if own == "" {
		return introspected{refusal: "this service cannot introspect tokens"}, nil
	}
	ttl := n.ttl(n.TokenTTL, DefaultTokenTTL)
	issued, expiresIn, err := tokenIntrospectCall(ctx, n.idp, n.base(), own, token)
	if IsRefusal(err) {
		refused := introspected{refusal: err.Error(), until: n.now().Add(ttl)}
		n.tokens.put(key, refused)
		return refused, nil
	}
	if err != nil {
		return introspected{}, err
	}
	jwt, claims, err := n.checkJWT(ctx, issued)
	if IsRefusal(err) {
		return introspected{refusal: err.Error()}, nil
	}
	if err != nil {
		return introspected{}, err
	}
	now := n.now()
	fresh := introspected{
		jwt: jwt, claims: claims, expires: expiryOf(claims),
		until: believeUntil(now, ttl, now.Add(time.Duration(max(0, expiresIn))*time.Second)),
	}
	n.tokens.put(key, fresh)
	return fresh, nil
}

func (n *Normalizer) ttl(set, def time.Duration) time.Duration {
	if set > 0 {
		return set
	}
	return def
}

// believeUntil: the token's remaining life less the margin, capped by ttl,
// never before now.
func believeUntil(now time.Time, ttl time.Duration, expiry time.Time) time.Time {
	usable := expiry.Sub(now) - tokenMargin
	return now.Add(max(0, min(ttl, usable)))
}

func expiryOf(c *Claims) time.Time {
	if c == nil || c.ExpiresAt == nil {
		return time.Time{}
	}
	return c.ExpiresAt.Time
}

const noBearer = "no bearer token"

// challenge is the 401: a Bearer challenge (naming the docker realm when
// Realm is set), then a Basic one, because maven, npm and git send their
// stored credential only to a scheme they know.
func (n *Normalizer) challenge(w http.ResponseWriter, r *http.Request, reason string) {
	authority := safeAuthority(r.Host)
	bearer := `Bearer realm="qits"`
	if h, _, _ := strings.Cut(authority, ":"); isPublicHost(h, n.Domain) {
		// qits-public's name is never a realm: no client is sent there to
		// log in (qits-3523).
		authority = "qits"
	} else if n.Realm {
		bearer = `Bearer realm="` + requestScheme(r) + "://" + authority + TokenPath + `",service="` + authority + `"`
	}
	if reason != noBearer {
		bearer += `,error="invalid_token"`
	}
	w.Header().Add("WWW-Authenticate", bearer)
	w.Header().Add("WWW-Authenticate", `Basic realm="`+authority+`"`)
	dockerError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
}

// unavailable is the 503 for an idp that could not be asked.
func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	dockerError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the identity provider could not be reached")
}

// dockerError writes the Distribution spec's error envelope.
func dockerError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"errors": []map[string]any{{"code": code, "message": message, "detail": nil}},
	})
}

// requestScheme is https on a TLS connection or behind something that
// terminated TLS and said so, else http.
func requestScheme(r *http.Request) string {
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return "https"
	}
	return "http"
}

// safeAuthority keeps only host-name characters, so a Host header cannot
// write its own realm into WWW-Authenticate.
func safeAuthority(host string) string {
	var b strings.Builder
	for _, c := range host {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == ':' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func carriesCredential(h string) bool {
	l := strings.ToLower(h)
	return strings.HasPrefix(l, "bearer ") || strings.HasPrefix(l, "basic ")
}

func isBearerJWT(h string) bool {
	if !strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return false
	}
	return !isToken(strings.TrimSpace(h[len("bearer "):]))
}

func isToken(v string) bool { return len(v) > len(TokenPrefix) && strings.HasPrefix(v, TokenPrefix) }

// decodeBasic returns the user and password of a Basic credential.
func decodeBasic(credential string) (string, string, bool) {
	raw, err := base64.StdEncoding.DecodeString(credential)
	if err != nil {
		return "", "", false
	}
	return strings.Cut(string(raw), ":")
}

// tokenFromBasic is the token a Basic credential carries as its password,
// whatever the user, or "".
func tokenFromBasic(credential string) string {
	if _, pw, ok := decodeBasic(credential); ok && isToken(pw) {
		return pw
	}
	return ""
}

// oauth2Token is the JWT of git's "oauth2:<JWT>" Basic credential, or "".
func oauth2Token(credential string) string {
	if user, pw, ok := decodeBasic(credential); ok && user == "oauth2" && pw != "" {
		return pw
	}
	return ""
}

// isClientCredentials: base64 of "<id>:<secret>", both non-empty.
func isClientCredentials(credential string) bool {
	user, pw, ok := decodeBasic(credential)
	return ok && user != "" && pw != ""
}

// stripQitsHeaders removes every X-Qits-* header: a caller who is not a
// platform service must not speak for one.
func stripQitsHeaders(h http.Header) {
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-qits-") {
			delete(h, name)
		}
	}
}

// cleanPath is the request's path when it is already clean: no encoded
// characters in it (RawPath empty, so no %2F), no empty, "." or ".."
// segment, no trailing slash. Anything else is not matched against a list.
func cleanPath(u *url.URL) (string, bool) {
	p := u.Path
	if u.RawPath != "" || p == "" || p[0] != '/' || path.Clean(p) != p {
		return "", false
	}
	return p, true
}

func isUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// offered is every subprotocol offered, in order, across header lines.
func offered(h http.Header) []string {
	var out []string
	for _, v := range h.Values(webSocketProtocol) {
		for _, e := range strings.Split(v, ",") {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
	}
	return out
}

func offersBearer(h http.Header) bool {
	for _, p := range offered(h) {
		if p == WebSocketBearerMarker {
			return true
		}
	}
	return false
}

// moveToAuthorization takes the token after the marker out of the offer and
// puts it in Authorization. The marker stays offered: the handler answers
// with it when it selects nothing else, as a browser that offered
// subprotocols fails a handshake that selects none.
func moveToAuthorization(h http.Header) bool {
	list := offered(h)
	at := -1
	for i, p := range list {
		if p == WebSocketBearerMarker {
			at = i
			break
		}
	}
	if at < 0 || at+1 >= len(list) || list[at+1] == WebSocketBearerMarker {
		return false
	}
	token := list[at+1]
	rest := append(append([]string{}, list[:at+1]...), list[at+2:]...)
	h.Set(webSocketProtocol, strings.Join(rest, ", "))
	h.Set("Authorization", "Bearer "+token)
	return true
}
