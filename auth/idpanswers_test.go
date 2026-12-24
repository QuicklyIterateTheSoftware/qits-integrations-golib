package auth

// What each answer of idp does to a caller (qits-5110). The tests run in a
// synctest bubble, so the retries wait on a fake clock, and idp is asked
// without a network.

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedIdp is mockIdp behind a transport that answers the first calls to
// its POST APIs as told.
type scriptedIdp struct {
	*mockIdp
	script []idpAnswer // one per call, the last one for good
	calls  int
}

type idpAnswer struct {
	status     int // 0: no answer at all; -1: what mockIdp says
	body       string
	retryAfter string
}

var (
	away    = idpAnswer{}
	works   = idpAnswer{status: -1}
	broken  = idpAnswer{status: 500, body: `{"error":"server_error"}`}
	errAway = errors.New("connection refused")
)

func (s *scriptedIdp) answer(script ...idpAnswer) { s.script, s.calls = script, 0 }

func (s *scriptedIdp) RoundTrip(r *http.Request) (*http.Response, error) {
	next := works
	if r.Method == http.MethodPost {
		next = s.script[min(s.calls, len(s.script)-1)]
		s.calls++
	}
	rec := httptest.NewRecorder()
	switch next.status {
	case 0:
		return nil, errAway
	case -1:
		s.srv.Config.Handler.ServeHTTP(rec, r)
	default:
		if next.retryAfter != "" {
			rec.Header().Set("Retry-After", next.retryAfter)
		}
		rec.WriteHeader(next.status)
		_, _ = rec.WriteString(next.body)
	}
	return rec.Result(), nil
}

// normalizer has the default retry window.
func (s *scriptedIdp) normalizer(log *slog.Logger) *Normalizer {
	n := s.mockIdp.normalizer()
	n.RetryWindow, n.Log = 0, log
	n.HTTPClient = &http.Client{Transport: s}
	n.Validator.Client = n.HTTPClient
	return n
}

func bubble(t *testing.T, test func(*testing.T, *scriptedIdp, *slog.Logger, *bytes.Buffer)) {
	idp := &scriptedIdp{mockIdp: newMockIdp(t)}
	synctest.Test(t, func(t *testing.T) {
		var logged bytes.Buffer
		test(t, idp, slog.New(slog.NewTextHandler(&logged, nil)), &logged)
	})
}

var ok = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

func TestOnlyIdpsOwnRefusalIsA401(t *testing.T) {
	for name, tc := range map[string]struct {
		answer        idpAnswer
		client, token int
		retried       bool
	}{
		"500, idp's own":              {broken, 503, 503, true},
		"500, a refusal's body":       {idpAnswer{status: 500, body: `{"error":"invalid_client"}`}, 503, 503, true},
		"502":                         {idpAnswer{status: 502, body: "<html>"}, 503, 503, true},
		"503":                         {idpAnswer{status: 503}, 503, 503, true},
		"504":                         {idpAnswer{status: 504}, 503, 503, true},
		"429":                         {idpAnswer{status: 429}, 503, 503, true},
		"401 invalid_client":          {idpAnswer{status: 401, body: `{"error":"invalid_client"}`}, 401, 503, false},
		"400 invalid_client":          {idpAnswer{status: 400, body: `{"error":"invalid_client"}`}, 401, 503, false},
		"401, no body":                {idpAnswer{status: 401}, 503, 503, false},
		"403 access_denied":           {idpAnswer{status: 403, body: `{"error":"access_denied"}`}, 503, 503, false},
		"400 invalid_request":         {idpAnswer{status: 400, body: `{"error":"invalid_request"}`}, 503, 503, false},
		"404 not_found":               {idpAnswer{status: 404, body: `{"error":"not_found"}`}, 503, 401, false},
		"404, no body":                {idpAnswer{status: 404}, 503, 503, false},
		"404 of another server":       {idpAnswer{status: 404, body: "404 page not found\n"}, 503, 503, false},
		"404, JSON of another":        {idpAnswer{status: 404, body: `{"message":"not_found"}`}, 503, 503, false},
		"200 of another server":       {idpAnswer{status: 200, body: "<html>"}, 503, 503, false},
		"200 without a token":         {idpAnswer{status: 200, body: `{}`}, 503, 503, false},
		"200 with a refusal's body":   {idpAnswer{status: 200, body: `{"error":"invalid_client"}`}, 503, 503, false},
		"204":                         {idpAnswer{status: 204}, 503, 503, false},
		"redirect that leads nowhere": {idpAnswer{status: 302}, 503, 503, false},
	} {
		for credential, want := range map[string]int{basic(mavenID, mavenPW): tc.client, "Bearer qits_tok_good": tc.token} {
			kind := "client"
			if credential == "Bearer qits_tok_good" {
				kind = "token"
			}
			t.Run(name+", "+kind, func(t *testing.T) {
				bubble(t, func(t *testing.T, idp *scriptedIdp, log *slog.Logger, _ *bytes.Buffer) {
					n := idp.normalizer(log)
					var s seen
					h := n.Middleware(s.handler())
					idp.answer(tc.answer)
					start := time.Now()
					rec := do(h, request("GET", "/x", credential))
					took := time.Since(start)
					if rec.Code != want || s.called {
						t.Fatalf("%d, want %d, called=%v", rec.Code, want, s.called)
					}
					if challenged := rec.Header().Get("WWW-Authenticate") != ""; challenged != (want == 401) {
						t.Errorf("challenge: %v", rec.Header())
					}
					if tc.retried && (idp.calls != 5 || took <= 0 || took > faultRetryWindow) || !tc.retried && (idp.calls != 1 || took != 0) {
						t.Errorf("%d calls in %s", idp.calls, took)
					}

					// The docker realm reads the answer the same, with its 502.
					viaRealm := credential
					if kind == "token" {
						viaRealm = basic("token", "qits_tok_good")
					}
					if got := realmGet(idp.normalizer(log), viaRealm).Code; got != map[int]int{401: 401, 503: 502}[want] {
						t.Errorf("realm: %d", got)
					}

					// idp is well again. Only a token's refusal is remembered.
					idp.answer(works)
					remembered := kind == "token" && want == 401
					if rec := do(h, request("GET", "/x", credential)); (rec.Code == 401) != remembered || !remembered && rec.Code != 200 {
						t.Errorf("after the recovery: %d", rec.Code)
					}
					time.Sleep(DefaultTokenTTL)
					if rec := do(h, request("GET", "/x", credential)); rec.Code != 200 {
						t.Errorf("after the cache's time: %d", rec.Code)
					}
				})
			})
		}
	}
}

func TestACallWaitsForAnIdpThatRecovers(t *testing.T) {
	seconds := func(v string) idpAnswer { return idpAnswer{status: 503, retryAfter: v} }
	longAway := make([]idpAnswer, 10) // about 14 s without an answer
	for name, tc := range map[string]struct {
		script []idpAnswer
		want   int
		took   time.Duration
	}{
		"two errors":                       {[]idpAnswer{broken, broken, works}, 200, 600 * time.Millisecond},
		"the wait idp asks for":            {[]idpAnswer{seconds("2"), works}, 200, 2 * time.Second},
		"a longer wait than the window":    {[]idpAnswer{seconds("60"), works}, 503, 0},
		"a wait that is no number":         {[]idpAnswer{seconds("Thu, 24 Dec 2026 10:00:00 GMT"), works}, 200, 200 * time.Millisecond},
		"errors after a long time away":    {append(longAway, broken, works), 200, 17 * time.Second},
		"away for good":                    {[]idpAnswer{away}, 503, 45 * time.Second},
		"away for good after an error":     {[]idpAnswer{broken, away}, 503, 45 * time.Second},
		"an error again and again, so few": {[]idpAnswer{broken}, 503, 3 * time.Second},
	} {
		for _, credential := range []string{basic(mavenID, mavenPW), "Bearer qits_tok_good"} {
			t.Run(name, func(t *testing.T) {
				bubble(t, func(t *testing.T, idp *scriptedIdp, log *slog.Logger, _ *bytes.Buffer) {
					h := idp.normalizer(log).Middleware(ok)
					idp.answer(tc.script...)
					start := time.Now()
					rec := do(h, request("GET", "/x", credential))
					if took := time.Since(start); rec.Code != tc.want || took > tc.took || took < tc.took-2*time.Second {
						t.Fatalf("%d after %s and %d calls, want %d after %s", rec.Code, took, idp.calls, tc.want, tc.took)
					}
				})
			})
		}
	}
}

func TestAServiceWhoseOwnClientIsRefusedSaysSoWithoutASecret(t *testing.T) {
	for _, answer := range []idpAnswer{{status: 401, body: `{"error":"invalid_client"}`}, {status: 403, body: `{"error":"access_denied"}`}} {
		bubble(t, func(t *testing.T, idp *scriptedIdp, log *slog.Logger, logged *bytes.Buffer) {
			idp.answer(answer)
			g := idp.sessionGate(log)
			do(idp.normalizer(log).Middleware(ok), request("GET", "/x", "Bearer qits_tok_good"))
			realmGet(idp.normalizer(log), basic("token", "qits_tok_good"))
			do(g.Middleware(ok), page("docs.qits.example.test", "/docs", "live-session"))
			lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
			if len(lines) != 3 {
				t.Fatalf("want one line per door: %q", lines)
			}
			own := strings.TrimPrefix(basic(ownID, ownSecret), "Basic ")
			for _, l := range lines {
				if !strings.Contains(l, "level=ERROR") || !strings.Contains(l, "own idp client") || !strings.Contains(l, oauthError([]byte(answer.body))) {
					t.Errorf("log %q", l)
				}
				for _, secret := range []string{"qits_tok_good", ownSecret, own, "live-session"} {
					if strings.Contains(l, secret) {
						t.Errorf("a secret in %q", l)
					}
				}
			}
		})
	}
}

func (s *scriptedIdp) sessionGate(log *slog.Logger) *SessionGate {
	g := s.gate()
	g.RetryWindow, g.Log, g.HTTPClient = 0, log, &http.Client{Transport: s}
	return g
}

// An idp that answers with an error vouches for no session, so a cached one
// answers for longer only while idp does not answer at all.
func TestAnErrorOfIdpKeepsNoSessionAlive(t *testing.T) {
	for name, tc := range map[string]struct {
		script []idpAnswer
		want   int
	}{
		"away":                 {[]idpAnswer{away}, 200},
		"an error":             {[]idpAnswer{broken}, 302},
		"an error, then away":  {[]idpAnswer{broken, away}, 302},
		"own client refused":   {[]idpAnswer{{status: 401}}, 302},
		"404 of a proxy":       {[]idpAnswer{{status: 404}}, 302},
		"200 naming nobody":    {[]idpAnswer{{status: 200, body: "{}"}}, 302},
		"the session is over":  {[]idpAnswer{{status: 404, body: `{"error":"not_found"}`}}, 302},
		"an error, then works": {[]idpAnswer{broken, works}, 200},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, idp *scriptedIdp, log *slog.Logger, _ *bytes.Buffer) {
				h := idp.sessionGate(log).Middleware(ok)
				visit := func() int { return do(h, page("docs.qits.example.test", "/docs", "live-session")).Code }
				idp.answer(works)
				if got := visit(); got != 200 {
					t.Fatal(got)
				}
				time.Sleep(DefaultSessionTTL)
				idp.answer(tc.script...)
				if got := visit(); got != tc.want {
					t.Fatalf("%d, want %d", got, tc.want)
				}
				if tc.want == 302 {
					idp.answer(away)
					if got := visit(); got != 302 {
						t.Fatalf("a dropped session came back: %d", got)
					}
				}
				idp.answer(works)
				if got := visit(); got != 200 {
					t.Fatalf("after the recovery: %d", got)
				}
			})
		})
	}
}
