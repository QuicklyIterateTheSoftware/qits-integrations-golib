package httpx

import (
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
			User:        clean(r.Header.Get(HeaderUser)),
			Roles:       clean(r.Header.Get(HeaderRoles)),
			OnBehalfOf:  clean(r.Header.Get(HeaderOnBehalfOf)),
		}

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

		done := serverStart(ctx, r)
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		inner := r.WithContext(With(ctx, in))
		next.ServeHTTP(rec, inner)

		// A ServeMux inside sets the pattern on the request it was given.
		route := inner.Pattern
		if r.Pattern == "" && route != "" {
			span.SetName(route)
			span.SetAttributes(attribute.String("http.route", route))
		}
		done(route, rec.status)
		span.SetAttributes(attribute.Int("http.response.status_code", rec.status))
		if rec.status >= 500 {
			span.SetStatus(codes.Error, http.StatusText(rec.status))
		}
	})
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
