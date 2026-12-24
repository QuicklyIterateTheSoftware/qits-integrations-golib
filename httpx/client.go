package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TokenSource gives the service's own bearer. auth.ClientCredentials is one.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// invalidator is the optional half of a TokenSource that can drop a refused token.
type invalidator interface{ Invalidate() }

// errPublicHost: the request has an Authorization of the caller's own and goes
// to a host that serves the public internet (isPublicHost).
var errPublicHost = errors.New("a public host gets no Authorization")

// Transport is an http.RoundTripper that sends the platform headers and,
// with Tokens set, the service's own bearer. It never overwrites a header the
// request already has.
//
// The bearer is the service's qits:system credential, so it goes only where
// BearerAllowed says: https hosts under qits.$QITS_DOMAIN, exactly
// https://nodes.$QITS_DOMAIN, and the origins in AllowedHosts. A request to any
// other URL goes out without it, and so does a request that follows a redirect
// to another host. Do not add outside hosts to AllowedHosts; call outside URLs
// with a plain http.Client.
//
// A request to a public host (isPublicHost) that has an Authorization of the
// caller's own fails and is not sent (qits-5079): the caller may have put a
// platform token there. Without one it goes out as any other request.
type Transport struct {
	// Base does the actual request; http.DefaultTransport when nil.
	Base http.RoundTripper
	// Tokens, when set, supplies "Authorization: Bearer". A token error fails the request.
	Tokens TokenSource
	// Caller is sent as X-Qits-Caller; ServiceName() when empty.
	Caller string
	// Environment is sent as X-Qits-Environment; Environment() when empty.
	Environment string
	// Domain is the platform domain for BearerAllowed; QITS_DOMAIN when empty.
	Domain string
	// AllowedHosts are further origins ("http://dev-qits-idp:8080") that may
	// get the bearer, for example wire aliases inside the platform.
	AllowedHosts []string
}

// NewClient returns an http.Client whose every request carries the platform
// headers, and the bearer from tokens where BearerAllowed admits the
// destination. tokens may be nil. A redirect to another host never carries
// an Authorization header, not even one the caller set, and a request with one
// to a public host fails (see Transport).
func NewClient(tokens TokenSource) *http.Client {
	t := &Transport{Tokens: tokens}
	return &http.Client{Transport: t, Timeout: 30 * time.Second, CheckRedirect: keepBearerOnRedirect(t.Domain, t.AllowedHosts)}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := r.Context()
	ctx, span := otel.Tracer(tracerName).Start(ctx, r.Method,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("server.address", r.URL.Host),
			attribute.String("url.full", r.URL.Redacted()),
		))
	defer span.End()

	req := r.Clone(ctx)
	t.decorate(ctx, req)
	sentBearer, err := t.authorize(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		closeBody(r)
		return nil, err
	}

	start := time.Now()
	res, err := t.base().RoundTrip(req)
	if err == nil && res.StatusCode == http.StatusUnauthorized && sentBearer {
		if retry, ok := t.retryWithNewToken(ctx, r, res); ok {
			res, err = retry()
		}
	}
	clientDone(ctx, req, start, res, err)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", res.StatusCode))
	if res.StatusCode >= 500 {
		span.SetStatus(codes.Error, http.StatusText(res.StatusCode))
	}
	return res, nil
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

func (t *Transport) decorate(ctx context.Context, req *http.Request) {
	propagator.Inject(ctx, propagation.HeaderCarrier(req.Header))
	caller := t.Caller
	if caller == "" {
		caller = ServiceName()
	}
	env := t.Environment
	if env == "" {
		env = Environment()
	}
	in := From(ctx)
	setIfAbsent(req.Header, HeaderCaller, caller)
	setIfAbsent(req.Header, HeaderEnvironment, env)
	setIfAbsent(req.Header, HeaderCausation, in.CausationID)
	setIfAbsent(req.Header, HeaderOnBehalfOf, in.OnBehalfOf)
	setIfAbsent(req.Header, HeaderOrigin, outgoingOrigin(ctx, in))
}

// outgoingOrigin is the origin trace id an outgoing call carries, as
// ChainContext.outgoing() has it: the chain's inside a request (or one set
// with WithOrigin); outside any, a chain starting at the current trace; ""
// where there is neither.
func outgoingOrigin(ctx context.Context, in Incoming) string {
	if in.OriginTraceID != "" {
		return in.OriginTraceID
	}
	if id := trace.SpanContextFromContext(ctx).TraceID(); id.IsValid() {
		return id.String()
	}
	return ""
}

// authorize sets the bearer unless the request has its own Authorization or
// goes where the bearer is not allowed. On a redirect that changed the host
// it sends none, and removes one the caller set. A public host never gets one:
// a request that has its own fails, a redirect is followed without it. It
// reports whether it set one.
func (t *Transport) authorize(ctx context.Context, req *http.Request) (bool, error) {
	if crossHostRedirect(req) {
		req.Header.Del("Authorization")
		return false, nil
	}
	if req.Header.Get("Authorization") != "" && isPublicHost(req.URL.Hostname(), t.Domain) {
		if req.Response == nil {
			return false, fmt.Errorf("httpx: %w: the request to %s is not sent", errPublicHost, req.URL.Host)
		}
		// Go copies the caller's header again on a later hop to a name below
		// the first host.
		req.Header.Del("Authorization")
		return false, nil
	}
	if req.Header.Get("Authorization") != "" && leftFirstHost(req) {
		// The same copy, for a host that is not public: from nodes.<domain> to
		// a node, whose own redirect is no cross-host one (qits-5014).
		req.Header.Del("Authorization")
		return false, nil
	}
	if t.Tokens == nil || req.Header.Get("Authorization") != "" || !BearerAllowed(req.URL, t.Domain, t.AllowedHosts) {
		return false, nil
	}
	tok, err := t.Tokens.Token(ctx)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return true, nil
}

// retryWithNewToken prepares one more attempt after a 401: the token held was
// refused (expired, or signed by a key the idp has replaced). It is possible
// only when the token source can drop its token and the body can be replayed.
func (t *Transport) retryWithNewToken(ctx context.Context, orig *http.Request, refused *http.Response) (func() (*http.Response, error), bool) {
	inv, ok := t.Tokens.(invalidator)
	if !ok || (orig.Body != nil && orig.Body != http.NoBody && orig.GetBody == nil) {
		return nil, false
	}
	return func() (*http.Response, error) {
		_, _ = io.Copy(io.Discard, io.LimitReader(refused.Body, 64<<10))
		refused.Body.Close()
		inv.Invalidate()
		req := orig.Clone(ctx)
		if orig.GetBody != nil {
			body, err := orig.GetBody()
			if err != nil {
				return nil, err
			}
			req.Body = body
		}
		t.decorate(ctx, req)
		if _, err := t.authorize(ctx, req); err != nil {
			return nil, err
		}
		return t.base().RoundTrip(req)
	}, true
}

// crossHostRedirect reports whether req follows a redirect from another
// scheme or host. The client sets req.Response on every redirected request.
func crossHostRedirect(req *http.Request) bool {
	if req.Response == nil || req.Response.Request == nil {
		return false
	}
	from := req.Response.Request.URL
	return normaliseOrigin(from.Scheme, from.Host) != normaliseOrigin(req.URL.Scheme, req.URL.Host)
}

// leftFirstHost reports whether req follows redirects that began at another
// scheme or host. The caller's Authorization was meant for that one alone.
func leftFirstHost(req *http.Request) bool {
	first := req
	for first.Response != nil && first.Response.Request != nil {
		first = first.Response.Request
	}
	return normaliseOrigin(first.URL.Scheme, first.URL.Host) != normaliseOrigin(req.URL.Scheme, req.URL.Host)
}

func setIfAbsent(h http.Header, name, value string) {
	if value != "" && h.Get(name) == "" {
		h.Set(name, value)
	}
}

func closeBody(r *http.Request) {
	if r.Body != nil {
		r.Body.Close()
	}
}
