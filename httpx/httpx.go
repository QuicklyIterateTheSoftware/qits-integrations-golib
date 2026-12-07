// Package httpx carries the platform's request headers across service
// boundaries, in both directions.
//
// Server side, Middleware reads what a caller sent and puts it on the request
// context. Client side, Transport writes it on every outgoing request, so a
// handler that calls another service with the request's context passes the
// chain on without touching a header:
//
//	traceparent          W3C trace context (otel spans when telemetry is set up)
//	X-Qits-Caller        who calls: this service's name (OTEL_SERVICE_NAME)
//	X-Qits-Environment   the caller's tier (QITS_ENVIRONMENT, else "platform")
//	X-Qits-Causation-Id  the event or request that caused this one
//	X-Qits-User, X-Qits-Roles, X-Qits-On-Behalf-Of   who the work is for
//	X-Qits-Origin-Trace-Id   the trace id of the chain's first call
//
// The origin trace id is what qits-toggles freezes an answer for, so every hop
// of one chain sees the same value. It follows qits-http-core's ChainContext
// and qits-auth-core's ChainRule: a request starts its own chain at its trace
// id (else a random one), so every request has an origin; a plain service
// client's well-formed X-Qits-Origin-Trace-Id and X-Qits-On-Behalf-Of are
// inherited once auth.Validator.Middleware has checked its bearer, and any
// other caller acts on behalf of its own sub. Transport sends the context's
// origin, else (outside a request) the current span's trace id.
//
// The user headers are information only. They never authorize anything: a
// service decides on the caller's bearer (qits-543), and the edge drops every
// X-Qits-* header an outside client sends.
//
// Transport also sends the service's own bearer when it is given a
// TokenSource, and on a 401 it gets a new token and tries once more.
package httpx

import (
	"context"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Header names.
const (
	HeaderTraceparent = "traceparent"
	HeaderCaller      = "X-Qits-Caller"
	HeaderEnvironment = "X-Qits-Environment"
	HeaderCausation   = "X-Qits-Causation-Id"
	HeaderUser        = "X-Qits-User"
	HeaderRoles       = "X-Qits-Roles"
	HeaderOnBehalfOf  = "X-Qits-On-Behalf-Of"
	HeaderOrigin      = "X-Qits-Origin-Trace-Id"
)

// CallerAttribute is the span attribute a received X-Qits-Caller is recorded as.
const CallerAttribute = "qits.caller"

// OriginAttribute is the span attribute the request's origin trace id is recorded as.
const OriginAttribute = "qits.origin_trace_id"

// maxCaller bounds a received caller name, as qits-http-core does.
const maxCaller = 128

// PlatformEnvironment is the tier sent when QITS_ENVIRONMENT is not set.
const PlatformEnvironment = "platform"

// Incoming holds what a caller sent. Empty fields were absent.
type Incoming struct {
	Caller      string
	Environment string
	// CausationID is a UUID in canonical form, or "" when absent or malformed.
	CausationID string
	User        string
	Roles       string
	// OnBehalfOf is the subject the chain acts for: a plain service client's
	// X-Qits-On-Behalf-Of, another checked caller's own sub, else "".
	OnBehalfOf string
	// OriginTraceID is the trace id of the chain's first call, 32 lowercase
	// hex. Middleware always sets it; "" only outside a request.
	OriginTraceID string
}

type incomingKey struct{}

// From returns what the middleware read off the current request.
func From(ctx context.Context) Incoming {
	in, _ := ctx.Value(incomingKey{}).(Incoming)
	return in
}

// With returns a context carrying in, for outgoing calls made outside a
// request (an event handler, a scheduled job).
func With(ctx context.Context, in Incoming) context.Context {
	return context.WithValue(ctx, incomingKey{}, in)
}

// WithCausation returns a context whose outgoing calls carry id as
// X-Qits-Causation-Id. A malformed id is ignored.
func WithCausation(ctx context.Context, id string) context.Context {
	in := From(ctx)
	in.CausationID = parseCausation(id)
	return With(ctx, in)
}

// WithOrigin returns a context whose outgoing calls carry traceID as
// X-Qits-Origin-Trace-Id, for work that continues a chain outside a request.
// A malformed id is ignored.
func WithOrigin(ctx context.Context, traceID string) context.Context {
	in := From(ctx)
	in.OriginTraceID = parseOrigin(traceID)
	return With(ctx, in)
}

// ServiceName is the caller name this service sends: OTEL_SERVICE_NAME, or
// the service.name in OTEL_RESOURCE_ATTRIBUTES.
func ServiceName() string {
	if s := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); s != "" {
		return s
	}
	for _, kv := range strings.Split(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), ",") {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.TrimSpace(k) == "service.name" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Environment is the tier this service sends: QITS_ENVIRONMENT, else "platform".
func Environment() string {
	if e := strings.TrimSpace(os.Getenv("QITS_ENVIRONMENT")); e != "" {
		return e
	}
	return PlatformEnvironment
}

// parseCausation returns the canonical lowercase UUID, or "" when s is not
// one. Lenient on purpose: a bad header is served like an absent one.
func parseCausation(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 36 {
		return ""
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return ""
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return ""
			}
		}
	}
	return s
}

// parseOrigin returns s when it is a valid W3C trace id written as 32
// lowercase hex, else "". Strict, as ChainContext.parseOrigin is: a value
// that is not exactly a trace id is served like an absent one.
func parseOrigin(s string) string {
	if len(s) != 32 || s == invalidTraceID {
		return ""
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return s
}

const invalidTraceID = "00000000000000000000000000000000"

// maxOnBehalfOf bounds an on-behalf-of subject, as
// ChainContext.ON_BEHALF_OF_MAX_LENGTH does.
const maxOnBehalfOf = 255

// parseOnBehalfOf returns s when it is a usable subject, else "". Strict, as
// ChainContext.parseOnBehalfOf is: blank, longer than maxOnBehalfOf
// characters, holding a control character or surrounded by whitespace is
// served like an absent one.
func parseOnBehalfOf(s string) string {
	if strings.TrimSpace(s) != s || s == "" || utf8.RuneCountInString(s) > maxOnBehalfOf {
		return ""
	}
	for _, c := range s {
		if unicode.IsControl(c) {
			return ""
		}
	}
	return s
}

func clean(v string) string { return strings.TrimSpace(v) }
