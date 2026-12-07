package toggles

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// PactBool is Client.Bool's call, one step and without the cache, for a
// consumer's pact test: contracts.TogglesPact runs it against a pact mock
// server through client. authorization is the bearer as sent
// ("Bearer <token>"). It returns the value, or the error Bool would return.
// Not for production use.
func PactBool(ctx context.Context, client *http.Client, baseURL, authorization, slug string) (bool, error) {
	token, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok {
		return false, fmt.Errorf("toggles: %q is no bearer", authorization)
	}
	if err := checkSlug(slug); err != nil {
		return false, err
	}
	return ask(ctx, client, strings.TrimSuffix(baseURL, "/"), staticToken(token), slug, "")
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }
