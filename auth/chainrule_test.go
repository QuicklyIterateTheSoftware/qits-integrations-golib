package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestPlainServiceClient follows ChainRuleTest.onlyAPlainServiceClientCounts
// (qits-auth-core): the claims are read off a signed token, so context_kind
// and act are parsed as the idp writes them.
func TestPlainServiceClient(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer()}
	cases := []struct {
		name   string
		groups []string
		mutate func(*Claims)
		want   bool
	}{
		{"service client", []string{RoleSystem, "clients/prod-qits-ci"}, nil, true},
		{"person", []string{RoleAdmin}, func(c *Claims) { c.CredentialType = "cli" }, false},
		{"person with qits:system", []string{RoleSystem}, func(c *Claims) { c.CredentialType = "cli" }, false},
		{"agent", []string{RoleAgent, RoleSystem}, func(c *Claims) { c.ContextKind = "project-agent" }, false},
		{"exchanged token", []string{RoleSystem}, func(c *Claims) { c.Act = json.RawMessage(`{"sub":"prod-qits-egress"}`) }, false},
		{"dyn- client", []string{RoleSystem}, func(c *Claims) { c.Subject = "dyn-0190d6b2" }, false},
		{"no qits:system", []string{RoleAdmin}, nil, false},
		{"no subject", []string{RoleSystem}, func(c *Claims) { c.Subject = "" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutate := func(c *Claims) {}
			if tc.mutate != nil {
				mutate = tc.mutate
			}
			claims, err := v.Validate(context.Background(), idp.mint(t, tc.groups, time.Hour, mutate))
			if err != nil {
				t.Fatal(err)
			}
			if got := claims.PlainServiceClient(); got != tc.want {
				t.Fatalf("PlainServiceClient() = %v, want %v (claims %+v)", got, tc.want, claims)
			}
		})
	}
	var none *Claims
	if none.PlainServiceClient() {
		t.Fatal("nil claims are no service client")
	}
}

// TestServiceProject reads the project of a service as qits-idp writes it (qits-5401).
func TestServiceProject(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer()}
	for _, want := range []string{"nodes", ""} {
		token := idp.mint(t, []string{RoleSystem}, time.Hour, func(c *Claims) { c.ServiceProject = want })
		payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(payload, &raw); err != nil {
			t.Fatal(err)
		}
		if got, has := raw["service_project"]; has != (want != "") || has && got != want {
			t.Fatalf("the token has %v", raw)
		}
		claims, err := v.Validate(context.Background(), token)
		if err != nil || claims.ServiceProject != want {
			t.Fatalf("%+v %v, want %q", claims, err, want)
		}
	}
}

// TestMiddlewareSettlesTheChain: behind httpx.Middleware the checked caller's
// verdict and sub reach the chain rule httpx left on the context (qits-3430);
// without httpx in front nothing changes.
func TestMiddlewareSettlesTheChain(t *testing.T) {
	idp := newFakeIdp(t)
	v := &Validator{IdpURL: idp.issuer()}
	type verdict struct {
		plain   bool
		subject string
	}
	var got *verdict
	h := v.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = r.Context().Value("verdict").(*verdict)
	}))
	call := func(token string, seam bool) {
		t.Helper()
		got = nil
		r := httptest.NewRequest(http.MethodGet, "/api/x", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		if seam {
			r = r.WithContext(context.WithValue(r.Context(), chainSeam, chainDecider(func(c context.Context, plain bool, subject string) context.Context {
				return context.WithValue(c, "verdict", &verdict{plain, subject})
			})))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
	}

	call(idp.mint(t, []string{RoleSystem}, time.Hour), true)
	if got == nil || !got.plain || got.subject != "dev-qits-go" {
		t.Fatalf("service client: %+v", got)
	}
	call(idp.mint(t, []string{RoleAgent}, time.Hour, func(c *Claims) { c.ContextKind = "project-agent"; c.Subject = "agent-1" }), true)
	if got == nil || got.plain || got.subject != "agent-1" {
		t.Fatalf("agent: %+v", got)
	}
	call(idp.mint(t, []string{RoleSystem}, time.Hour), false)
	if got != nil {
		t.Fatalf("no seam, yet %+v", got)
	}
}

func TestSettleChainOutsideHttpxLeavesTheContext(t *testing.T) {
	ctx := context.Background()
	if SettleChain(ctx, &Claims{Groups: []string{RoleSystem}}) != ctx {
		t.Fatal("no seam, yet the context changed")
	}
	seamed := context.WithValue(ctx, chainSeam, chainDecider(func(c context.Context, _ bool, _ string) context.Context {
		t.Fatal("applied without claims")
		return c
	}))
	if SettleChain(seamed, nil) != seamed {
		t.Fatal("nil claims changed the context")
	}
}
