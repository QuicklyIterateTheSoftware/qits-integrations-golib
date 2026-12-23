package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestServerAndClientMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(old) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{name}", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("GET /fail", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	mux.HandleFunc("GET /abort", func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("GET /cut", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic(http.ErrAbortHandler)
	})
	panics := make(chan any, 2)
	handler := Middleware(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				panics <- p
				panic(p)
			}
		}()
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	client := NewClient(nil)
	for _, p := range []string{"/abort", "/cut"} {
		if res, err := client.Get(srv.URL + p); err == nil {
			res.Body.Close()
			t.Errorf("%s was answered", p)
		}
		if p := <-panics; p != http.ErrAbortHandler {
			t.Errorf("the server got %v", p)
		}
	}
	for _, p := range []string{"/repos/a", "/repos/b", "/fail"} {
		res, err := client.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	hist := map[string]metricdata.Histogram[float64]{}
	var active metricdata.Sum[int64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Histogram[float64]:
				hist[m.Name] = d
			case metricdata.Sum[int64]:
				if m.Name == "http.server.active_requests" {
					active = d
				}
			}
		}
	}

	count := func(name string, want ...attribute.KeyValue) uint64 {
		var n uint64
		for _, dp := range hist[name].DataPoints {
			ok := true
			for _, kv := range want {
				if v, has := dp.Attributes.Value(kv.Key); !has || v != kv.Value {
					ok = false
				}
			}
			if ok {
				n += dp.Count
			}
		}
		return n
	}
	if n := count("http.server.request.duration",
		attribute.String("http.route", "GET /repos/{name}"),
		attribute.String("http.request.method", "GET"),
		attribute.Int("http.response.status_code", 200)); n != 2 {
		t.Errorf("server count for GET /repos/{name} = %d, want 2", n)
	}
	if n := count("http.server.request.duration",
		attribute.String("http.route", "GET /fail"),
		attribute.String("error.type", "502")); n != 1 {
		t.Errorf("server count for GET /fail = %d, want 1", n)
	}
	for route, status := range map[string]int{"GET /abort": 500, "GET /cut": 200} {
		if n := count("http.server.request.duration",
			attribute.String("http.route", route),
			attribute.Int("http.response.status_code", status)); n != 1 {
			t.Errorf("server count for %s = %d, want 1", route, n)
		}
	}
	if n := count("http.client.request.duration",
		attribute.String("server.address", "127.0.0.1"),
		attribute.Int("http.response.status_code", 200)); n != 2 {
		t.Errorf("client count = %d, want 2", n)
	}
	for _, dp := range active.DataPoints {
		if dp.Value != 0 {
			t.Errorf("active requests = %d after all finished", dp.Value)
		}
	}
	if len(active.DataPoints) == 0 {
		t.Error("no http.server.active_requests")
	}
}

func TestUnknownMethodIsOther(t *testing.T) {
	if method("BREW") != "_OTHER" || method("GET") != "GET" {
		t.Fatal("method normalisation")
	}
}
