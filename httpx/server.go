package httpx

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"math/rand/v2"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "qits-integrations-golib/httpx"

// propagator is always W3C trace context and baggage, never the global one:
// the global propagator is a no-op until a telemetry setup replaces it, and
// traceparent must pass through a service even when it exports nothing.
var propagator = propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})

// Middleware reads the platform headers into the request context and opens a
// SERVER span that continues the caller's trace. It also records the HTTP
// server metrics (metrics.go), with the route of the ServeMux it wraps. Without a telemetry setup
// the span is a no-op, and the caller's traceparent still reaches outgoing
// calls unchanged.
//
// The chain (OriginTraceID, OnBehalfOf) starts as an anonymous request's: the
// request's own trace id, on behalf of nobody. The chain headers a caller
// sent count only once auth.Validator.Middleware has checked its bearer, as
// qits-auth-core's ChainRule has it: a plain service client's well-formed
// headers are inherited; anyone else starts its own chain on behalf of its
// own sub (qits-3430).
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))

		caller := clean(r.Header.Get(HeaderCaller))
		if len(caller) > maxCaller {
			caller = caller[:maxCaller]
		}
		in := Incoming{
			Caller:      caller,
			Environment: clean(r.Header.Get(HeaderEnvironment)),
			CausationID: parseCausation(r.Header.Get(HeaderCausation)),
		}
		statedOrigin := parseOrigin(r.Header.Get(HeaderOrigin))
		statedOnBehalfOf := parseOnBehalfOf(r.Header.Get(HeaderOnBehalfOf))

		name := r.Method
		if r.Pattern != "" {
			name = r.Pattern
		}
		attrs := []attribute.KeyValue{
			attribute.String("http.request.method", r.Method),
			attribute.String("url.path", r.URL.Path),
		}
		if caller != "" {
			attrs = append(attrs, attribute.String(CallerAttribute, caller))
		}
		ctx, span := otel.Tracer(tracerName).Start(ctx, name,
			trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
		defer span.End()
		own := ownOrigin(span.SpanContext())
		in.OriginTraceID = own
		span.SetAttributes(attribute.String(OriginAttribute, own))
		ctx = context.WithValue(With(ctx, in), chainSeam, chainDecider(func(c context.Context, plain bool, subject string) context.Context {
			in := From(c)
			in.OriginTraceID, in.OnBehalfOf = decideChain(plain, statedOrigin, statedOnBehalfOf, own, subject)
			trace.SpanFromContext(c).SetAttributes(attribute.String(OriginAttribute, in.OriginTraceID))
			return With(c, in)
		}))

		done := serverStart(ctx, r)
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		inner := r.WithContext(ctx)
		// Deferred, so a handler that panics is counted too: with
		// http.ErrAbortHandler it cuts a broken answer.
		returned := false
		defer func() {
			// A ServeMux inside sets the pattern on the request it was given.
			route := inner.Pattern
			if r.Pattern == "" && route != "" {
				span.SetName(route)
				span.SetAttributes(attribute.String("http.route", route))
			}
			if !returned && !rec.written {
				rec.status = http.StatusInternalServerError // no answer went out
			}
			done(route, rec.status)
			span.SetAttributes(attribute.Int("http.response.status_code", rec.status))
			if rec.status >= 500 {
				span.SetStatus(codes.Error, http.StatusText(rec.status))
			}
		}()
		next.ServeHTTP(rec, inner)
		returned = true
	})
}

// CallerGone reports whether r failed with err only because its own caller
// went away: r's context was cancelled by the caller and err is that
// cancellation. A door logs such a failure at debug, since nothing is broken
// (qits-4800):
//
//	if httpx.CallerGone(r, err) {
//		log.Debug(msg, "error", err)
//	} else {
//		log.Error(msg, "error", err)
//	}
//
// It is false, so the failure stays an error, when
//
//   - a call beneath was cancelled or timed out while the caller waits;
//   - the server's own deadline on r passed, or the server cancelled r with a
//     cause (context.WithCancelCause, or a signal.NotifyContext as the
//     BaseContext);
//   - the failure is another one and the caller left as well;
//   - the request body broke off or was too large. net/http reports that as a
//     read error, not as a cancellation, and an unexpected EOF can as well be
//     an answer from beneath. The door that reads the body answers it 400 or
//     413.
//
// Over HTTP/1 net/http notices a caller who left only once the request body is
// read to its end. http.Server.Shutdown cancels no request. Close does, by
// closing the connections, and that looks like a caller who left.
//
// err must wrap its cause (%w): one that only prints "context canceled" is not
// recognised. Pass the request as the handler got it, not one with a context
// the service cancels itself.
func CallerGone(r *http.Request, err error) bool { return callerGone(r.Context(), err) }

// decideChain is qits-auth-core's ChainRule.decide for a checked caller.
// Only a plain service client may state a chain: its well-formed origin is
// inherited (else its own trace starts the chain) and so is its on-behalf-of
// (else nobody). Everyone else speaks for itself: the chain starts at the
// request's own trace id, on behalf of the bearer's sub. That is the second
// wall; the first is the edge, which strips X-Qits-* from every caller but a
// qits:system bearer.
func decideChain(plain bool, statedOrigin, statedOnBehalfOf, own, subject string) (origin, onBehalfOf string) {
	if !plain {
		return own, parseOnBehalfOf(subject)
	}
	if statedOrigin != "" {
		return statedOrigin, statedOnBehalfOf
	}
	return own, statedOnBehalfOf
}

// ownOrigin is the origin a request starts its own chain at: its trace id
// (the caller's traceparent, or the span's new trace); with no trace id at all
// a random one stands in, so a request always has an origin.
func ownOrigin(own trace.SpanContext) string {
	if own.TraceID().IsValid() {
		return own.TraceID().String()
	}
	return randomTraceID()
}

// randomTraceID is a valid trace id drawn per call. It needs no cryptographic
// strength: it only keeps one chain apart from the next.
func randomTraceID() string {
	var b [16]byte
	for {
		binary.BigEndian.PutUint64(b[:8], rand.Uint64())
		binary.BigEndian.PutUint64(b[8:], rand.Uint64())
		if id := hex.EncodeToString(b[:]); id != invalidTraceID {
			return id
		}
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status  int
	written bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.written {
		s.status, s.written = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.written = true
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer (flush, deadlines).
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
