// Package health serves the probe paths the platform's deployer uses:
// /q/health/live and /q/health/ready, plus /q/health for both.
//
// The paths and the JSON body match what a Quarkus service answers
// (SmallRye Health), so a Go service is probed the same way:
//
//	{"status":"UP","checks":[{"name":"database","status":"UP"}]}
//
// Status is 200 when every check is UP and 503 when one is DOWN. A check is a
// function; it is DOWN when it returns an error or does not answer within the
// timeout.
package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Check reports whether one part of the service works. Return nil for UP.
type Check func(ctx context.Context) error

// Paths of the probes.
const (
	LivePath  = "/q/health/live"
	ReadyPath = "/q/health/ready"
	AllPath   = "/q/health"
)

// DefaultTimeout is how long one check may take before it counts as DOWN.
const DefaultTimeout = 5 * time.Second

type named struct {
	name  string
	check Check
}

// Registry holds the liveness and readiness checks. The zero value is ready to
// use and answers UP with no checks.
type Registry struct {
	// Timeout per check; DefaultTimeout when zero.
	Timeout time.Duration

	mu    sync.RWMutex
	live  []named
	ready []named
}

// AddLiveness adds a check that decides whether the process must be restarted.
// Keep these cheap and local: a dependency that is down is not a reason to
// restart.
func (r *Registry) AddLiveness(name string, c Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.live = append(r.live, named{name, c})
}

// AddReadiness adds a check that decides whether the service takes traffic,
// for example a database ping.
func (r *Registry) AddReadiness(name string, c Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ready = append(r.ready, named{name, c})
}

// Register mounts the three probe paths on mux.
func (r *Registry) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+LivePath, r.serve(func() []named { return r.live }))
	mux.HandleFunc("GET "+ReadyPath, r.serve(func() []named { return r.ready }))
	mux.HandleFunc("GET "+AllPath, r.serve(func() []named {
		return append(append([]named(nil), r.live...), r.ready...)
	}))
}

// CheckResult is one entry of the "checks" array.
type CheckResult struct {
	Name   string            `json:"name"`
	Status string            `json:"status"`
	Data   map[string]string `json:"data,omitempty"`
}

// Response is the body of every probe.
type Response struct {
	Status string        `json:"status"`
	Checks []CheckResult `json:"checks"`
}

// Status values.
const (
	Up   = "UP"
	Down = "DOWN"
)

func (r *Registry) serve(pick func() []named) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		r.mu.RLock()
		checks := append([]named(nil), pick()...)
		r.mu.RUnlock()

		resp := r.run(req.Context(), checks)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if resp.Status != Up {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func (r *Registry) run(ctx context.Context, checks []named) Response {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	results := make([]CheckResult, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = runOne(ctx, c, timeout)
		}()
	}
	wg.Wait()
	resp := Response{Status: Up, Checks: results}
	for _, res := range results {
		if res.Status != Up {
			resp.Status = Down
		}
	}
	return resp
}

func runOne(ctx context.Context, c named, timeout time.Duration) (res CheckResult) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res = CheckResult{Name: c.name, Status: Up}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- errors.New("check panicked")
			}
		}()
		done <- c.check(ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			res.Status = Down
			res.Data = map[string]string{"error": err.Error()}
		}
	case <-ctx.Done():
		res.Status = Down
		res.Data = map[string]string{"error": "check did not answer in " + timeout.String()}
	}
	return res
}
