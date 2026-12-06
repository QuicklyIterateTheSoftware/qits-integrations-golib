package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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
