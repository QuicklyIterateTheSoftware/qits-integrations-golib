package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Tenth review: one strict reader. A second qits-session in any spelling a
// lenient reader accepts means no session; Chrome sends a longer-Path cookie
// first, so "first wins" would let a planted cookie win.
func TestTheSessionCookieIsReadStrictly(t *testing.T) {
	const n = "qits-session"
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{"qits-session=V"}, "V"},
		{[]string{"theme=dark; qits-session=V; tz=CET"}, "V"},
		{[]string{`qits-session="V"`}, "V"},
		{[]string{"x=1; qits-session=V"}, "V"},
		// The reviewer's headers.
		{[]string{"qits-session=V; ,qits-session=A"}, ""},
		{[]string{"qits-session=V; x=1,qits-session=A"}, ""},
		{[]string{"qits-session=V, qits-session=A"}, ""},
		{[]string{"qits-session=A; qits-session=V"}, ""},
		// Other spellings and places.
		{[]string{"qits-session=V; QITS-SESSION=A"}, ""},
		{[]string{"qits-session=V;qits-session=A"}, ""},
		{[]string{"qits-session=V; qits-session =A"}, ""},
		{[]string{"qits-session=V", "qits-session=A"}, ""},
		{[]string{"qits-session=V; \"qits-session=A\""}, ""},
		{[]string{"QITS-SESSION=V"}, ""},
		{[]string{" ,qits-session=V"}, ""},
		{[]string{"qits-session=V,x"}, ""},
		{[]string{"qits-session=V x"}, ""},
		{[]string{"qits-session="}, ""},
		{[]string{"my-qits-session=V"}, ""},
		{[]string{"theme=dark"}, ""},
		{nil, ""},
	} {
		if got := sessionCookie(tc.lines, n); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.lines, got, tc.want)
		}
	}
}

// The gate itself: a planted cookie sent first, or a second value in any
// spelling, is no session, even when one of the values is live.
func TestTheGateTreatsTwoSessionCookiesAsNone(t *testing.T) {
	idp := newMockIdp(t)
	h := idp.gate().Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	for _, header := range []string{
		"qits-session=live-session; qits-session=stale",
		"qits-session=stale; ,qits-session=live-session",
		"qits-session=stale; x=1,qits-session=live-session",
		"qits-session=stale, qits-session=live-session",
	} {
		r := httptest.NewRequest("GET", "https://docs.qits.example.test/docs/guide", nil)
		r.Header.Set("Accept", "text/html")
		r.Header.Set("Cookie", header)
		if rec := do(h, r); rec.Code != 302 {
			t.Errorf("%q: %d, want 302 (signed out)", header, rec.Code)
		}
	}
	r := httptest.NewRequest("GET", "https://docs.qits.example.test/docs/guide", nil)
	r.Header.Set("Cookie", "x=1; qits-session=live-session")
	if rec := do(h, r); rec.Code != 200 {
		t.Errorf("one clean value: %d, want 200", rec.Code)
	}
}

// Eleventh review: a request that came through qits-public (its Host, or
// the X-Forwarded-Host publicclaim sets, is the public host) has no
// session, whatever cookie it carries and whatever the gate's CookieName.
// The service need not repeat the name in publicclaim's PlatformCookies.
func TestAPublicHostRequestHasNoSession(t *testing.T) {
	idp := newMockIdp(t)
	for _, name := range []string{"", "sid"} {
		g := idp.gate()
		g.CookieName = name
		cookie := name
		if cookie == "" {
			cookie = DefaultSessionCookie
		}
		reached := false
		h := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached = true }))
		for _, public := range []struct{ host, forwarded string }{
			{"public.qits.example.test", ""},
			{"PUBLIC.qits.example.test:443", ""},
			{"svc.internal:8080", "public.qits.example.test"},
		} {
			reached = false
			r := httptest.NewRequest("GET", "https://"+public.host+"/docs/guide", nil)
			r.Host = public.host
			if public.forwarded != "" {
				r.Header.Set("X-Forwarded-Host", public.forwarded)
			}
			r.Header.Set("Accept", "text/html")
			r.Header.Set("Cookie", cookie+"=live-session")
			rec := do(h, r)
			if reached || rec.Code == 200 {
				t.Errorf("CookieName %q, Host %q: the handler was reached (%d)", name, public.host, rec.Code)
			}
		}
		// The same cookie on a platform host is the session.
		r := httptest.NewRequest("GET", "https://docs.qits.example.test/docs/guide", nil)
		r.Header.Set("Cookie", cookie+"=live-session")
		if rec := do(h, r); rec.Code != 200 {
			t.Errorf("CookieName %q on a platform host: %d, want 200", name, rec.Code)
		}
	}
}
