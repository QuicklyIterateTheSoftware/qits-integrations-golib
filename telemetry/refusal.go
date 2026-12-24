package telemetry

import (
	"net/http"
	"sync"
	"time"
)

// RefusalPause is how long nothing is sent after a 401 or 403, for a caller
// with Options.OnRefused.
const RefusalPause = 10 * time.Minute

// refusalTransport stops asking a collector that refuses the sender. It
// answers in the collector's place, so that the exporters drop the batch
// without a retry and without an error line for each one.
type refusalTransport struct {
	base      http.RoundTripper
	onRefused func(status int)

	mu    sync.Mutex
	until time.Time
	told  bool
}

func (p *refusalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	paused := time.Now().Before(p.until)
	p.mu.Unlock()
	if paused {
		if r.Body != nil {
			r.Body.Close()
		}
		return dropped(r), nil
	}

	base := p.base
	if base == nil {
		base = http.DefaultTransport
	}
	res, err := base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusUnauthorized && res.StatusCode != http.StatusForbidden {
		if res.StatusCode < 300 {
			p.mu.Lock()
			p.told = false
			p.mu.Unlock()
		}
		return res, nil
	}
	res.Body.Close()

	p.mu.Lock()
	first := !p.told
	p.told = true
	p.until = time.Now().Add(RefusalPause)
	p.mu.Unlock()
	if first {
		p.onRefused(res.StatusCode)
	}
	return dropped(r), nil
}

func dropped(r *http.Request) *http.Response {
	return &http.Response{
		Status: "204 No Content", StatusCode: http.StatusNoContent,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: http.NoBody, Request: r,
	}
}
