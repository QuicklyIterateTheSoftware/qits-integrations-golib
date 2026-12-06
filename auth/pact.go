package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// The calls this package makes to qits-idp, one step each, for a consumer's
// pact test: contracts.IdpPact runs them against a pact mock server through
// client, so the pact records what this code really sends. A service passes
// them as they are:
//
//	contracts.IdpPact(t, contracts.IdpCalls{
//		Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
//	}).Run(t)
//
// They are not for production use.

// PactDiscover reads the discovery document at idpURL, as a Validator does on
// its first bearer, and fails unless it names an issuer and a JWKS address.
func PactDiscover(ctx context.Context, client *http.Client, idpURL string) error {
	v := &Validator{IdpURL: idpURL, Client: client}
	if err := v.discover(ctx); err != nil {
		return err
	}
	if v.issuer == "" || v.jwksURI == "" {
		return fmt.Errorf("auth: the discovery document named no issuer or jwks_uri")
	}
	return nil
}

// PactJWKS reads the signing keys at jwksURL, as a Validator does for a key
// id it does not know, and fails unless it found an RSA key named kid.
func PactJWKS(ctx context.Context, client *http.Client, jwksURL, kid string) error {
	v := &Validator{Client: client, jwksURI: jwksURL, issuer: "pact"}
	_, err := v.key(ctx, kid)
	return err
}

// PactMint mints a client-credentials token at tokenURL, as
// ClientCredentials.Token does, and fails unless the idp answered one.
func PactMint(ctx context.Context, client *http.Client, tokenURL, clientID, clientSecret string) error {
	c := &ClientCredentials{TokenURL: strings.TrimRight(tokenURL, "/"), ClientID: clientID, ClientSecret: clientSecret, Client: client}
	token, err := c.Token(ctx)
	if err == nil && token == "" {
		err = fmt.Errorf("auth: the idp answered no token")
	}
	return err
}

// PactGrant spends a caller's Basic client id and secret (authorization, as
// the caller sent it) at <idpURL>/token, as Normalizer and DockerRealm do.
// It fails unless idp issued a token; a refusal is an error too.
func PactGrant(ctx context.Context, client *http.Client, idpURL, authorization string) error {
	credential, ok := strings.CutPrefix(authorization, "Basic ")
	if !ok {
		return fmt.Errorf("auth: %q is no HTTP Basic credential", authorization)
	}
	status, token, _, err := grantCall(ctx, newIdpCaller(client, time.Millisecond), strings.TrimRight(idpURL, "/"), credential)
	return pactAnswer("grant", status, token != "", err)
}

// PactIntrospectToken asks <idpURL>/api/tokens/introspect about token with
// the service's own client, as Normalizer does for a qits_tok_ credential.
// It fails unless idp answered the JWT the token stands for.
func PactIntrospectToken(ctx context.Context, client *http.Client, idpURL, clientID, clientSecret, token string) error {
	own := basicOf(&ClientCredentials{ClientID: clientID, ClientSecret: clientSecret})
	status, jwt, _, err := tokenIntrospectCall(ctx, newIdpCaller(client, time.Millisecond), strings.TrimRight(idpURL, "/"), own, token)
	return pactAnswer("token introspection", status, jwt != "", err)
}

// PactIntrospectSession asks <idpURL>/api/sessions/introspect about a
// session cookie with the service's own client, as SessionGate does. It
// fails unless idp answered a session naming a user.
func PactIntrospectSession(ctx context.Context, client *http.Client, idpURL, clientID, clientSecret, cookie string) error {
	own := basicOf(&ClientCredentials{ClientID: clientID, ClientSecret: clientSecret})
	status, s, err := sessionIntrospectCall(ctx, newIdpCaller(client, time.Millisecond), strings.TrimRight(idpURL, "/"), own, cookie)
	return pactAnswer("session introspection", status, s != nil, err)
}

func pactAnswer(call string, status int, held bool, err error) error {
	switch {
	case err != nil:
		return err
	case status != http.StatusOK:
		return refusedBecause(fmt.Sprintf("auth: the idp refused the %s with %d", call, status))
	case !held:
		return fmt.Errorf("auth: the idp's %s answer holds nothing usable", call)
	}
	return nil
}
