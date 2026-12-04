// Package trust makes a service trust the platform's own CA, and can get the
// service a workload certificate from qits-certificates.
//
// Anchors fetches the CA bundle from qits-certificates
// (https://certificates.qits.$QITS_DOMAIN/certificates/api/anchors, or
// QITS_TRUST_ANCHORS_URL) with the service's bearer, and revalidates it by
// ETag. It takes a bundle only when every certificate in it is a CA, and keeps
// the bundle it has when a fetch fails. Pool returns the system roots plus the
// anchors; a container that was handed QITS_TRUST_ANCHORS (a PEM bundle) gets
// those as well.
//
// This is the Go side of qits-trust-core.
package trust

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// TokenSource gives the service's bearer. auth.ClientCredentials is one.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type invalidator interface{ Invalidate() }

// PEMType is the media type the anchors API answers with.
const PEMType = "application/x-pem-file"

// AnchorsURL returns QITS_TRUST_ANCHORS_URL, else the anchors API under
// QITS_DOMAIN, else "".
func AnchorsURL() string {
	if u := strings.TrimSpace(os.Getenv("QITS_TRUST_ANCHORS_URL")); u != "" {
		return u
	}
	if d := strings.TrimSpace(os.Getenv("QITS_DOMAIN")); d != "" {
		return "https://certificates.qits." + d + "/certificates/api/anchors"
	}
	return ""
}

// Anchors holds the platform's CA bundle. Create it with NewAnchors.
type Anchors struct {
	url    string
	tokens TokenSource
	client *http.Client
	log    *slog.Logger

	mu      sync.RWMutex
	pem     []byte
	etag    string
	failing bool
}

// NewAnchors returns an Anchors for url (AnchorsURL() when empty). tokens may
// be nil; the API then answers 401 unless it is open.
func NewAnchors(url string, tokens TokenSource) *Anchors {
	if url == "" {
		url = AnchorsURL()
	}
	return &Anchors{url: url, tokens: tokens, client: &http.Client{Timeout: 10 * time.Second}, log: slog.Default()}
}

// PEM returns the bundle held, or nil before the first good fetch.
func (a *Anchors) PEM() []byte {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.pem
}

// Pool returns the system roots plus the fetched anchors plus
// QITS_TRUST_ANCHORS. Build a new transport from it after the anchors change.
func (a *Anchors) Pool() *x509.CertPool {
	pool := basePool()
	if b := a.PEM(); b != nil {
		pool.AppendCertsFromPEM(b)
	}
	return pool
}

// EnvPool returns the system roots plus QITS_TRUST_ANCHORS, for a process that
// does not fetch the anchors itself.
func EnvPool() *x509.CertPool { return basePool() }

func basePool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if env := os.Getenv("QITS_TRUST_ANCHORS"); env != "" {
		pool.AppendCertsFromPEM([]byte(env))
	}
	return pool
}

// Poll fetches the bundle once. A failure keeps the bundle held and is
// returned; Run logs it instead.
func (a *Anchors) Poll(ctx context.Context) error {
	if a.url == "" {
		return errors.New("trust: no anchors URL (QITS_TRUST_ANCHORS_URL or QITS_DOMAIN)")
	}
	status, err := a.fetch(ctx)
	if status == http.StatusUnauthorized && a.tokens != nil {
		if inv, ok := a.tokens.(invalidator); ok {
			inv.Invalidate()
			_, err = a.fetch(ctx)
		}
	}
	return err
}

// Run polls until ctx ends: every initialRetry (30 s) until a bundle is held,
// then every poll (10 min). It logs one warning per run of failures.
func (a *Anchors) Run(ctx context.Context, poll, initialRetry time.Duration) {
	if poll <= 0 {
		poll = 10 * time.Minute
	}
	if initialRetry <= 0 {
		initialRetry = 30 * time.Second
	}
	for {
		err := a.Poll(ctx)
		a.report(err)
		wait := poll
		if a.PEM() == nil {
			wait = initialRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (a *Anchors) report(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case err == nil && a.failing:
		a.failing = false
		a.log.Info("trust anchors are reachable again", "url", a.url)
	case err != nil && !a.failing:
		a.failing = true
		a.log.Warn("trust anchors could not be fetched; keeping what is held. Said once until a fetch succeeds.",
			"url", a.url, "error", err, "held", a.pem != nil)
	}
}

func (a *Anchors) fetch(ctx context.Context) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return 0, fmt.Errorf("trust: %w", err)
	}
	req.Header.Set("Accept", PEMType)
	if a.tokens != nil {
		tok, err := a.tokens.Token(ctx)
		if err != nil {
			return 0, fmt.Errorf("trust: no bearer: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	a.mu.RLock()
	held, etag := a.pem, a.etag
	a.mu.RUnlock()
	if held != nil && etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := a.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("trust: GET %s: %w", a.url, err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotModified:
		if held == nil {
			return res.StatusCode, errors.New("trust: 304 while no bundle is held")
		}
		return res.StatusCode, nil
	case http.StatusOK:
	default:
		return res.StatusCode, fmt.Errorf("trust: GET %s answered %d", a.url, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return res.StatusCode, fmt.Errorf("trust: %w", err)
	}
	if err := CheckBundle(body); err != nil {
		return res.StatusCode, err
	}
	a.mu.Lock()
	changed := !bytes.Equal(a.pem, body)
	a.pem, a.etag = body, res.Header.Get("ETag")
	a.mu.Unlock()
	if changed {
		a.log.Info("trust anchors taken", "url", a.url, "bytes", len(body), "etag", a.etag)
	}
	return res.StatusCode, nil
}

// CheckBundle accepts a PEM body that holds at least one certificate, every
// one of them a CA. Anything else (a leaf, an HTML error page, garbage) is
// refused: what is trusted must be nothing but trust anchors.
func CheckBundle(body []byte) error {
	rest := body
	n := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("trust: certificate %d does not parse: %w", n, err)
		}
		if !cert.BasicConstraintsValid || !cert.IsCA {
			return fmt.Errorf("trust: certificate %d (%s) is not a CA", n, cert.Subject)
		}
		n++
	}
	if n == 0 {
		return errors.New("trust: the body holds no PEM certificate")
	}
	return nil
}
