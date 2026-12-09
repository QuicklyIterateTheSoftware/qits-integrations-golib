package cors

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const domain = "example.test"

func serve(t *testing.T, r *http.Request, inner http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	Middleware(domain)(inner).ServeHTTP(rec, r)
	return rec
}

func upstream(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "DELETE")
	w.Header().Set("Vary", "Accept")
	w.WriteHeader(http.StatusOK)
}

func TestAnOriginUnderTheDomainIsEchoedWithCredentials(t *testing.T) {
	for _, origin := range []string{"https://ci.qits.example.test", "https://qits.example.test", "https://example.test", "https://CI.qits.Example.Test"} {
		r := httptest.NewRequest("GET", "/x", nil)
		r.Header.Set("Origin", origin)
		rec := serve(t, r, upstream)
		h := rec.Header()
		if h.Get(AllowOrigin) != origin || h.Get(AllowCredentials) != "true" || h.Get(ExposeHeaders) != Exposed {
			t.Errorf("%s: headers = %v", origin, h)
		}
		if h.Get("Access-Control-Allow-Methods") != "" {
			t.Errorf("%s: the handler's Access-Control-* header survived: %v", origin, h)
		}
		if got := h.Values("Vary"); len(got) != 2 || got[0] != "Accept" || got[1] != "Origin" {
			t.Errorf("%s: Vary = %v", origin, got)
		}
	}
}

func TestALoopbackPageIsEchoedWithoutCredentials(t *testing.T) {
	for _, origin := range []string{"http://localhost:4200", "http://127.0.0.1", "http://localhost"} {
		r := httptest.NewRequest("GET", "/x", nil)
		r.Header.Set("Origin", origin)
		h := serve(t, r, upstream).Header()
		if h.Get(AllowOrigin) != origin || h.Get(AllowCredentials) != "" {
			t.Errorf("%s: headers = %v", origin, h)
		}
	}
}

func TestAForeignOriginGetsNoAllowOrigin(t *testing.T) {
	for _, origin := range []string{
		"https://evil.test", "https://example.test.evil.test", "https://evilexample.test",
		"http://ci.qits.example.test", "https://ci.qits.example.test:8443", "https://ci.qits.example.test/",
		"https://localhost:4200", "http://localhost.evil.test", "http://localhost:99999", "http://127.0.0.1:80x", "",
		// qits-3523: qits-public's host may be hostile; "null" (a sandboxed or
		// file page) and other names under the domain are no platform page.
		"https://public.qits.example.test", "https://x.public.qits.example.test", "null",
		"https://a.b.c.d.example.test", "https://app.acme.example.test",
	} {
		r := httptest.NewRequest("GET", "/x", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		h := serve(t, r, upstream).Header()
		if h.Get(AllowOrigin) != "" || h.Get(AllowCredentials) != "" {
			t.Errorf("%q: headers = %v", origin, h)
		}
		if h.Get("Vary") == "" {
			t.Errorf("%q: no Vary", origin)
		}
	}
}

func TestAnAdmittedPreflightIsAnsweredHereBeforeTheHandler(t *testing.T) {
	r := httptest.NewRequest("OPTIONS", "/projects/api/x", nil)
	r.Header.Set("Origin", "https://ci.qits.example.test")
	r.Header.Set(RequestMethod, "PUT")
	r.Header.Set(RequestHeaders, "authorization, content-type")
	called := false
	rec := serve(t, r, func(http.ResponseWriter, *http.Request) { called = true })
	h := rec.Header()
	if called || rec.Code != http.StatusNoContent {
		t.Fatalf("called=%v code=%d", called, rec.Code)
	}
	if h.Get(AllowMethods) != "PUT" || h.Get(AllowHeaders) != "authorization, content-type" ||
		h.Get(MaxAge) != PreflightMaxAge || h.Get(AllowCredentials) != "true" || h.Get(ExposeHeaders) != "" {
		t.Fatalf("headers = %v", h)
	}
	if got := h.Values("Vary"); len(got) != 3 {
		t.Fatalf("Vary = %v", got)
	}
}

func TestAForeignPreflightReachesTheHandler(t *testing.T) {
	r := httptest.NewRequest("OPTIONS", "/x", nil)
	r.Header.Set("Origin", "https://evil.test")
	r.Header.Set(RequestMethod, "PUT")
	called := false
	serve(t, r, func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(401) })
	if !called {
		t.Fatal("a foreign preflight was answered here")
	}
}

func TestAHandlerThatWritesNothingStillGetsTheRule(t *testing.T) {
	r := httptest.NewRequest("GET", "/x", nil)
	r.Header.Set("Origin", "https://example.test")
	h := serve(t, r, func(http.ResponseWriter, *http.Request) {}).Header()
	if h.Get(AllowOrigin) != "https://example.test" {
		t.Fatalf("headers = %v", h)
	}
}

func TestFlushAndHijackPassThrough(t *testing.T) {
	var w http.ResponseWriter = &writer{ResponseWriter: httptest.NewRecorder(), apply: func(http.Header) {}}
	if _, ok := w.(http.Flusher); !ok {
		t.Fatal("not a Flusher")
	}
	if _, ok := w.(http.Hijacker); !ok {
		t.Fatal("not a Hijacker")
	}
}
