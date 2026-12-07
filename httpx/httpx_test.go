package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeTokens struct {
	n           atomic.Int32
	invalidated atomic.Int32
	err         error
}

func (f *fakeTokens) Token(context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return "tok-" + string(rune('0'+f.n.Add(1))), nil
}

func (f *fakeTokens) Invalidate() { f.invalidated.Add(1) }

const (
	traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	traceID     = "4bf92f3577b34da6a3ce929d0e0e4736" // traceparent's
	cause       = "0190d6b2-8a3c-7d4e-9f00-112233445566"
)

// TestHeadersPassThrough sends a request through a service: the inbound
// headers reach the downstream call made with the request's context.
func TestHeadersPassThrough(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "qits-go-demo")
	t.Setenv("QITS_ENVIRONMENT", "")

	var downstream http.Header
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstream = r.Header.Clone()
	}))
	defer down.Close()

	tokens := &fakeTokens{}
	client := &http.Client{Transport: &Transport{Tokens: tokens, AllowedHosts: []string{down.URL}}}
	var seen Incoming
	svc := httptest.NewServer(Middleware(serviceClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = From(r.Context())
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, down.URL, nil)
		res, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		res.Body.Close()
	}))))
	defer svc.Close()

	req, _ := http.NewRequest(http.MethodGet, svc.URL+"/api/x", nil)
	req.Header.Set("traceparent", traceparent)
	req.Header.Set(HeaderCaller, "  qits-ci  ")
	req.Header.Set(HeaderEnvironment, "dev")
	req.Header.Set(HeaderCausation, strings.ToUpper(cause))
	req.Header.Set(HeaderUser, "alice")
	req.Header.Set(HeaderRoles, "qits:admin")
	req.Header.Set(HeaderOnBehalfOf, "bob")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	want := Incoming{Caller: "qits-ci", Environment: "dev", CausationID: cause, User: "alice", Roles: "qits:admin", OnBehalfOf: "bob", OriginTraceID: traceID}
	if seen != want {
		t.Fatalf("incoming = %+v, want %+v", seen, want)
	}
	checks := map[string]string{
		"Traceparent":     traceparent,
		HeaderCaller:      "qits-go-demo",
		HeaderEnvironment: PlatformEnvironment,
		HeaderCausation:   cause,
		HeaderUser:        "alice",
		HeaderRoles:       "qits:admin",
		HeaderOnBehalfOf:  "bob",
		HeaderOrigin:      traceID,
		"Authorization":   "Bearer tok-1",
	}
	for name, value := range checks {
		if got := downstream.Get(name); got != value {
			t.Errorf("downstream %s = %q, want %q", name, got, value)
		}
	}
}

func TestMalformedCausationIsDropped(t *testing.T) {
	var seen Incoming
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = From(r.Context()) }))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(HeaderCausation, "not-a-uuid")
	r.Header.Set(HeaderCaller, strings.Repeat("x", 300))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if seen.CausationID != "" || len(seen.Caller) != maxCaller {
		t.Fatalf("%+v", seen)
	}
}

func TestWithCausationOutsideARequest(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get(HeaderCausation) }))
	defer srv.Close()
	ctx := WithCausation(context.Background(), cause)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	res, err := NewClient(nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got != cause {
		t.Fatalf("causation = %q", got)
	}
}

func TestExplicitHeadersWin(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Authorization", "Bearer someone-elses")
	req.Header.Set(HeaderCaller, "explicit")
	res, err := (&http.Client{Transport: &Transport{Tokens: &fakeTokens{}, Caller: "mine"}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got.Get("Authorization") != "Bearer someone-elses" || got.Get(HeaderCaller) != "explicit" {
		t.Fatalf("%v", got)
	}
}

func TestRetriesOnceWithANewTokenAfter401(t *testing.T) {
	var calls atomic.Int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if r.Header.Get("Authorization") != "Bearer tok-2" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	tokens := &fakeTokens{}
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("payload"))
	res, err := allowing(tokens, srv.URL).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || calls.Load() != 2 || tokens.invalidated.Load() != 1 {
		t.Fatalf("status %d, calls %d, invalidated %d", res.StatusCode, calls.Load(), tokens.invalidated.Load())
	}
	if bodies[1] != "payload" {
		t.Fatalf("retry body = %q", bodies[1])
	}
}

func TestTokenErrorFailsTheRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the request went out without a bearer")
	}))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	if _, err := allowing(&fakeTokens{err: errors.New("idp down")}, srv.URL).Do(req); err == nil {
		t.Fatal("no error")
	}
}

func TestServiceNameFromResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=dev, service.name=qits-x")
	if got := ServiceName(); got != "qits-x" {
		t.Fatalf("ServiceName = %q", got)
	}
}

// allowing is a client whose bearer may go to the given test server origins.
func allowing(tokens TokenSource, origins ...string) *http.Client {
	return &http.Client{Transport: &Transport{Tokens: tokens, AllowedHosts: origins}}
}
