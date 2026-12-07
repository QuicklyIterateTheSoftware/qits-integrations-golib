package httpx

import "context"

// chainSeam is the context key under which httpx.Middleware leaves the
// request's chain rule for auth.Validator.Middleware to apply once the bearer
// is checked (qits-3430, qits-auth-core's ChainRule). The two packages never
// import each other, so the key is a plain string both carry; this file is
// copied in httpx and auth, and chainseam_test.go at the root holds the
// copies equal.
const chainSeam = "qits.chain-rule"

// chainDecider settles the request's chain for a checked caller: plain is
// whether it is a plain service client (Claims.PlainServiceClient), subject
// its bearer's sub. It returns the context the handler runs with.
type chainDecider = func(ctx context.Context, plain bool, subject string) context.Context
