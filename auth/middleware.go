package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

type claimsKey struct{}

// ClaimsFrom returns the checked claims the middleware put on the request
// context, or nil.
func ClaimsFrom(ctx context.Context) *Claims {
	c, _ := ctx.Value(claimsKey{}).(*Claims)
	return c
}

// WithClaims returns a context carrying claims. For tests and for code that
// checks a token outside the middleware.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}

// Middleware admits a request whose bearer is valid and carries at least one
// of roles; with no roles any valid bearer is admitted. A token with
// qits:system is always admitted. It answers 401 without a valid bearer, 403
// with the wrong roles, and 503 when the idp cannot be reached to check keys.
//
// Behind httpx.Middleware it also settles the call chain for the checked
// caller (qits-3430, qits-auth-core's ChainRule): a plain service client's
// X-Qits-Origin-Trace-Id and X-Qits-On-Behalf-Of are inherited, and anyone
// else starts its own chain on behalf of its own sub.
func (v *Validator) Middleware(roles ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := bearer(r)
			if !ok {
				refuse(w, http.StatusUnauthorized, "bearer token required")
				return
			}
			claims, err := v.Validate(r.Context(), raw)
			if err != nil {
				if errors.Is(err, ErrUnauthenticated) {
					refuse(w, http.StatusUnauthorized, "invalid bearer token")
				} else {
					refuse(w, http.StatusServiceUnavailable, "cannot check the bearer now")
				}
				return
			}
			if !admitted(claims, roles) {
				refuse(w, http.StatusForbidden, "the token's roles do not allow this")
				return
			}
			ctx := WithClaims(r.Context(), claims)
			if decide, ok := ctx.Value(chainSeam).(chainDecider); ok {
				ctx = decide(ctx, claims.PlainServiceClient(), claims.Subject)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func admitted(c *Claims, roles []string) bool {
	if len(roles) == 0 || c.HasRole(RoleSystem) {
		return true
	}
	for _, role := range roles {
		if c.HasRole(role) {
			return true
		}
	}
	return false
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func refuse(w http.ResponseWriter, status int, msg string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="qits"`)
	}
	http.Error(w, msg, status)
}
