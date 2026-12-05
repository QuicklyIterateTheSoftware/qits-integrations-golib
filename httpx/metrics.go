package httpx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// HTTP metrics, with the semantic-convention names and attributes:
//
//	http.server.request.duration  s  http.request.method, http.route, http.response.status_code, url.scheme, error.type
//	http.server.active_requests      http.request.method, url.scheme
//	http.client.request.duration  s  http.request.method, server.address, server.port, http.response.status_code, error.type
//
// The count of requests is the histogram's count. They go to the global
// meter provider, so they export once telemetry.Setup has run.

// durationBuckets are the semantic conventions' advice for HTTP durations.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

type instruments struct {
	provider     metric.MeterProvider
	serverDur    metric.Float64Histogram
	serverActive metric.Int64UpDownCounter
	clientDur    metric.Float64Histogram
}

var current atomic.Pointer[instruments]

// meters returns the instruments of the current global provider, built again
// when the provider changed.
func meters() *instruments {
	mp := otel.GetMeterProvider()
	if in := current.Load(); in != nil && in.provider == mp {
		return in
	}
	m := mp.Meter(tracerName)
	in := &instruments{provider: mp}
	in.serverDur, _ = m.Float64Histogram("http.server.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP server requests."), metric.WithExplicitBucketBoundaries(durationBuckets...))
	in.serverActive, _ = m.Int64UpDownCounter("http.server.active_requests", metric.WithUnit("{request}"),
		metric.WithDescription("Number of active HTTP server requests."))
	in.clientDur, _ = m.Float64Histogram("http.client.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP client requests."), metric.WithExplicitBucketBoundaries(durationBuckets...))
	current.Store(in)
	return in
}

// method returns the method as the conventions name it: a known method, or
// _OTHER, so a client cannot grow the series without bound.
func method(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return m
	}
	return "_OTHER"
}

func scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// serverStart counts the request as active; the returned function records
// its duration with the route the mux matched.
func serverStart(ctx context.Context, r *http.Request) func(route string, status int) {
	in := meters()
	start := time.Now()
	active := metric.WithAttributeSet(attribute.NewSet(
		attribute.String("http.request.method", method(r.Method)),
		attribute.String("url.scheme", scheme(r))))
	in.serverActive.Add(ctx, 1, active)
	return func(route string, status int) {
		in.serverActive.Add(ctx, -1, active)
		attrs := []attribute.KeyValue{
			attribute.String("http.request.method", method(r.Method)),
			attribute.String("url.scheme", scheme(r)),
			attribute.Int("http.response.status_code", status),
		}
		if route != "" {
			attrs = append(attrs, attribute.String("http.route", route))
		}
		if status >= 500 {
			attrs = append(attrs, attribute.String("error.type", strconv.Itoa(status)))
		}
		in.serverDur.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
	}
}

// clientDone records one client request; res is nil when it failed.
func clientDone(ctx context.Context, r *http.Request, start time.Time, res *http.Response, err error) {
	host, port := r.URL.Hostname(), r.URL.Port()
	if port == "" {
		port = "80"
		if r.URL.Scheme == "https" {
			port = "443"
		}
	}
	attrs := []attribute.KeyValue{
		attribute.String("http.request.method", method(r.Method)),
		attribute.String("server.address", host),
	}
	if p, perr := strconv.Atoi(port); perr == nil {
		attrs = append(attrs, attribute.Int("server.port", p))
	}
	switch {
	case err != nil:
		attrs = append(attrs, attribute.String("error.type", errorType(err)))
	case res != nil:
		attrs = append(attrs, attribute.Int("http.response.status_code", res.StatusCode))
		if res.StatusCode >= 500 {
			attrs = append(attrs, attribute.String("error.type", strconv.Itoa(res.StatusCode)))
		}
	}
	meters().clientDur.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
}

// errorType is a low-cardinality name for a failed request.
func errorType(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "_OTHER"
}
