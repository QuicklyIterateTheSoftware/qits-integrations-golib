package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPactProbesMakeTheLibrarysCalls(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+id+":"+secret)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/idp/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": "https://idp", "jwks_uri": "http://x/idp/jwks"})
		case "/idp/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k", "use": "sig", "n": "AQAB", "e": "AQAB"}}})
		case "/idp/token":
			_ = r.ParseForm()
			if r.PostForm.Get("grant_type") != "client_credentials" {
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "expires_in": 3600})
		}
	}))
	defer srv.Close()
	ctx := t.Context()
	if err := PactDiscover(ctx, srv.Client(), srv.URL+"/idp"); err != nil {
		t.Fatal(err)
	}
	if err := PactJWKS(ctx, srv.Client(), srv.URL+"/idp/jwks", "k"); err != nil {
		t.Fatal(err)
	}
	if err := PactJWKS(ctx, srv.Client(), srv.URL+"/idp/jwks", "other"); err == nil {
		t.Fatal("an unknown key id passed")
	}
	if err := PactMint(ctx, srv.Client(), srv.URL+"/idp/token", "id", "secret"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(seen, "\n"); !strings.Contains(got, "POST /idp/token id:secret") || !strings.HasPrefix(got, "GET /idp/.well-known/openid-configuration") {
		t.Fatalf("calls:\n%s", got)
	}
}
