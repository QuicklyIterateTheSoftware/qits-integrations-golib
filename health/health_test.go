package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func get(t *testing.T, srv *httptest.Server, path string) (int, Response) {
	t.Helper()
	res, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body Response
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, body
}

func TestEndpointsAnswer(t *testing.T) {
	var reg Registry
	reg.AddLiveness("process", func(context.Context) error { return nil })
	dbUp := true
	reg.AddReadiness("database", func(context.Context) error {
		if dbUp {
			return nil
		}
		return errors.New("connection refused")
	})
	mux := http.NewServeMux()
	reg.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	if code, body := get(t, srv, LivePath); code != 200 || body.Status != Up || len(body.Checks) != 1 {
		t.Fatalf("live: %d %+v", code, body)
	}
	if code, body := get(t, srv, ReadyPath); code != 200 || body.Status != Up {
		t.Fatalf("ready: %d %+v", code, body)
	}
	dbUp = false
	code, body := get(t, srv, ReadyPath)
	if code != 503 || body.Status != Down || body.Checks[0].Data["error"] != "connection refused" {
		t.Fatalf("ready with the database down: %d %+v", code, body)
	}
	if code, _ := get(t, srv, LivePath); code != 200 {
		t.Fatalf("a down database must not fail liveness, got %d", code)
	}
	if code, body := get(t, srv, AllPath); code != 503 || len(body.Checks) != 2 {
		t.Fatalf("all: %d %+v", code, body)
	}
}

func TestNoChecksIsUp(t *testing.T) {
	var reg Registry
	mux := http.NewServeMux()
	reg.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if code, body := get(t, srv, ReadyPath); code != 200 || body.Status != Up {
		t.Fatalf("%d %+v", code, body)
	}
}

func TestSlowAndPanickingChecksAreDown(t *testing.T) {
	reg := Registry{Timeout: 20 * time.Millisecond}
	reg.AddReadiness("slow", func(ctx context.Context) error { time.Sleep(time.Second); return nil })
	reg.AddReadiness("panics", func(context.Context) error { panic("boom") })
	resp := reg.run(context.Background(), reg.ready)
	if resp.Status != Down || resp.Checks[0].Status != Down || resp.Checks[1].Status != Down {
		t.Fatalf("%+v", resp)
	}
}
