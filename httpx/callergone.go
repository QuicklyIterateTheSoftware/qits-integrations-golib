package httpx

// This file is the same in httpx and auth (only the package line differs):
// the packages of this module never import each other. callergone_test.go in
// the root holds the copies equal.

import (
	"context"
	"errors"
)

// callerGone is httpx.CallerGone's rule, for the request whose context is ctx.
//
// It asks for the context's cause, not its error: net/http cancels a request
// it lost the caller of without a cause, while a cancellation of the server's
// own can name one, and is no caller who left.
func callerGone(ctx context.Context, err error) bool {
	return context.Cause(ctx) == context.Canceled && errors.Is(err, context.Canceled)
}
