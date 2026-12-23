package auth

// A request its caller cancelled is no fault of the service, so no part of
// this package logs it above debug (qits-4800). Every other failure to ask
// idp keeps its level.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// cancelledBeneath is a transport whose call is cancelled, but not by the caller.
type cancelledBeneath struct{}

func (cancelledBeneath) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, context.Canceled
}

func TestACancelledRequestIsNotLoggedAsAFault(t *testing.T) {
	idp := newMockIdp(t)
	jwt := idp.mint(t, []string{RoleSystem}, time.Hour)
	reached := make(chan struct{}, 1)
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // net/http sees a caller leave only after the body
		select {
		case reached <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(silent.Close)

	normalizer := func(c *http.Client, log *slog.Logger) *Normalizer {
		n := idp.normalizer()
		n.IdpURL, n.HTTPClient, n.RetryWindow, n.Log = silent.URL, c, time.Millisecond, log
		n.Validator = &Validator{IdpURL: silent.URL, Client: c}
		return n
	}
	gate := func(c *http.Client, log *slog.Logger) *SessionGate {
		g := idp.gate()
		g.IdpURL, g.HTTPClient, g.RetryWindow, g.Log = silent.URL, c, time.Millisecond, log
		return g
	}
	realm := func(authorization string) func(*http.Client, *slog.Logger) (http.Handler, *http.Request) {
		return func(c *http.Client, log *slog.Logger) (http.Handler, *http.Request) {
			return &DockerRealm{Normalizer: normalizer(c, log)}, request(http.MethodGet, TokenPath, authorization)
		}
	}
	for _, door := range []struct {
		name, level string
		build       func(*http.Client, *slog.Logger) (http.Handler, *http.Request)
	}{
		{"a session", "ERROR", func(c *http.Client, log *slog.Logger) (http.Handler, *http.Request) {
			return gate(c, log).Middleware(http.NotFoundHandler()), page("docs.qits.example.test", "/docs", "live-session")
		}},
		{"a cached session", "WARN", func(c *http.Client, log *slog.Logger) (http.Handler, *http.Request) {
			g := gate(c, log)
			h := g.Middleware(http.NotFoundHandler())
			g.sessions.put(fingerprint("live-session"), cachedSession{&Session{Username: "ada", ExpiresAt: time.Now().Add(time.Hour)}, time.Now()})
			return h, page("docs.qits.example.test", "/docs", "live-session")
		}},
		{"a credential", "WARN", func(c *http.Client, log *slog.Logger) (http.Handler, *http.Request) {
			return normalizer(c, log).Middleware(http.NotFoundHandler()), request(http.MethodGet, "/x", "Bearer qits_tok_good")
		}},
		{"a JWT", "WARN", func(c *http.Client, log *slog.Logger) (http.Handler, *http.Request) {
			return normalizer(c, log).Middleware(http.NotFoundHandler()), request(http.MethodGet, "/x", "Bearer "+jwt)
		}},
		{"the realm, a token", "WARN", realm(basic("token", "qits_tok_good"))},
		{"the realm, a JWT", "WARN", realm(basic("oauth2", jwt))},
		{"the realm, a client", "WARN", realm(basic("id", "secret"))},
	} {
		logged := func(c *http.Client, serve func(http.Handler, *http.Request)) string {
			var out bytes.Buffer
			h, r := door.build(c, slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
			serve(h, r)
			return out.String()
		}
		t.Run(door.name, func(t *testing.T) {
			got := logged(silent.Client(), func(h http.Handler, r *http.Request) {
				ctx, leave := context.WithCancel(r.Context())
				defer leave()
				go func() { <-reached; leave() }()
				h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))
			})
			if strings.Count(got, "level=") != 1 || !strings.Contains(got, "level=DEBUG") {
				t.Errorf("the caller left, want one DEBUG line: %q", got)
			}
			got = logged(&http.Client{Transport: cancelledBeneath{}}, func(h http.Handler, r *http.Request) {
				h.ServeHTTP(httptest.NewRecorder(), r)
			})
			if strings.Count(got, "level=") != 1 || !strings.Contains(got, "level="+door.level) {
				t.Errorf("the call beneath was cancelled while the caller waits, want one %s line: %q", door.level, got)
			}
		})
	}
}

// idp is away and the caller gives up while it is asked again: idp being away
// is the failure, and the caller who left does not hide it.
func TestACallerWhoLeavesDoesNotHideThatTheIdpIsAway(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	refused := errors.New("connection refused")
	calls := 0
	c := newIdpCaller(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if calls++; calls == 1 {
			return nil, refused
		}
		leave()
		return nil, context.Canceled
	})}, time.Minute)
	_, _, err := c.post(ctx, "http://idp.example.test/token", "Basic x", "text/plain", nil)
	if calls != 2 || !errors.Is(err, refused) || !errors.Is(err, errIdpUnreachable) || callerGone(ctx, err) {
		t.Fatalf("after %d calls: %v", calls, err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
