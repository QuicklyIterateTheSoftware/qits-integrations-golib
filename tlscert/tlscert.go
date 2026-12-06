// Package tlscert holds the platform's public certificate in memory and keeps
// it current from qits-certificates (qits-3258). *Holder implements
// tlsserve.CertSource: pass it as tlsserve.Options.Source.
//
// Boot order, so a listener binds at once and serves a real certificate as
// early as it can:
//
//  1. the certificate the deployer injected at deploy time
//     (QITS_RESOURCE_CERTIFICATE_PEM, _KEY, _SERIAL);
//  2. a fetch from qits-certificates (API A1, port 8443), with backoff from
//     1 s doubling to 30 s;
//  3. until one of them holds a certificate: a self-signed placeholder, and
//     Ready() false.
//
// A new certificate is fetched at notAfter − 7 days (hourly after that while
// qits-certificates still has no newer one), and when HandleEvent hears that
// one is needed:
//
//   - CertificateIssued: only when one of the names this service serves
//     (QITS_SERVED_HOSTS) is not covered by the held certificate and is by
//     the new one. Without served names every new certificate is taken.
//   - CertificateExpiring: when it names the held serial and a newer one exists.
//
// The fetch is GET with the service's bearer and If-None-Match "<serial>",
// over TLS checked against the platform anchors. A certificate is swapped in
// with an atomic pointer: the next handshake gets it, with no restart.
//
// The package imports no eventstream. Wire HandleEvent into the service's
// own listener:
//
//	eventstream.Listener{ConsumerID: "my-service-certificates",
//		Names: []string{"CertificateIssued", "CertificateExpiring"},
//		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
//			return holder.HandleEvent(f.Name, []byte(f.Payload))
//		}}
package tlscert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// TokenSource gives the service's bearer. auth.ClientCredentials is one.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// AnchorPool gives the pool the certificates API's server certificate is
// checked against. *trust.Anchors is one.
type AnchorPool interface {
	Pool() *x509.CertPool
}

type invalidator interface{ Invalidate() }

// The deployer's variables (qits-3258, D1).
const (
	EnvPEM         = "QITS_RESOURCE_CERTIFICATE_PEM"
	EnvKey         = "QITS_RESOURCE_CERTIFICATE_KEY"
	EnvSerial      = "QITS_RESOURCE_CERTIFICATE_SERIAL"
	EnvServedHosts = "QITS_SERVED_HOSTS"
)

// The event names HandleEvent acts on.
const (
	EventIssued   = "CertificateIssued"
	EventExpiring = "CertificateExpiring"
)

// Timing.
const (
	RenewBefore     = 7 * 24 * time.Hour
	firstBackoff    = time.Second
	maxBackoff      = 30 * time.Second
	afterDeadline   = time.Hour
	placeholderName = "placeholder.invalid"
)

// DefaultURL is the certificates API A1 on the wire alias:
// https://<QITS_ENVIRONMENT, else dev>-qits-certificates:8443/certificates/api/public-certificate.
func DefaultURL() string {
	return defaultOrigin() + "/certificates/api/public-certificate"
}

func defaultOrigin() string {
	env := strings.TrimSpace(os.Getenv("QITS_ENVIRONMENT"))
	if env == "" || env == "platform" {
		env = "dev"
	}
	return "https://" + env + "-qits-certificates:8443"
}

// Options configure New.
type Options struct {
	// URL of API A1; DefaultURL() when empty. It must be https.
	URL string
	// Tokens gives the bearer: a qits:system token of the service's own
	// application principal. Required.
	Tokens TokenSource
	// Anchors checks the API's server certificate. Nil: the system roots
	// plus QITS_TRUST_ANCHORS.
	Anchors AnchorPool
	// ServedHosts are the names the service serves; QITS_SERVED_HOSTS when nil.
	ServedHosts []string
	// AllowedHosts are further origins that may get the bearer. The default
	// URL's origin and https under qits.$QITS_DOMAIN always may.
	AllowedHosts []string
	// Client replaces the HTTP client (tests). Its transport must check the
	// server: the answer carries the private key.
	Client *http.Client
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Log defaults to slog.Default().
	Log *slog.Logger
}

// Holder holds the certificate. Create it with New.
type Holder struct {
	opts    Options
	url     string
	served  []string
	held    atomic.Pointer[held]
	wake    chan struct{}
	failing bool
}

type held struct {
	cert     *tls.Certificate
	serial   string
	names    []string
	notAfter time.Time
	real     bool
}

// New returns a Holder that holds the deployer's certificate, or a
// placeholder. It fetches nothing yet: Run does.
func New(opts Options) (*Holder, error) {
	u := opts.URL
	if u == "" {
		u = DefaultURL()
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, fmt.Errorf("tlscert: %s is not an https URL; the answer carries the private key", redactURL(u))
	}
	if opts.Tokens == nil {
		return nil, errors.New("tlscert: the certificates API needs the service's bearer (Options.Tokens)")
	}
	served := opts.ServedHosts
	if served == nil {
		served = strings.Split(os.Getenv(EnvServedHosts), ",")
	}
	h := &Holder{opts: opts, url: u, wake: make(chan struct{}, 1)}
	for _, s := range served {
		if s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ".")); s != "" {
			h.served = append(h.served, s)
		}
	}
	if pemChain := os.Getenv(EnvPEM); pemChain != "" {
		got, err := build([]byte(pemChain), []byte(os.Getenv(EnvKey)), strings.TrimSpace(os.Getenv(EnvSerial)))
		if err != nil {
			h.log().Warn("the certificate the deployer injected does not load; starting with a placeholder", "error", err)
		} else {
			h.held.Store(got)
			h.log().Info("public certificate taken from the deployment", "serial", got.serial, "notAfter", got.notAfter)
		}
	}
	if h.held.Load() == nil {
		p, err := placeholder(h.served, h.now())
		if err != nil {
			return nil, err
		}
		h.held.Store(p)
	}
	return h, nil
}

func (h *Holder) now() time.Time {
	if h.opts.Now != nil {
		return h.opts.Now()
	}
	return time.Now()
}

func (h *Holder) log() *slog.Logger {
	if h.opts.Log != nil {
		return h.opts.Log
	}
	return slog.Default()
}

// GetCertificate returns the certificate held. It fits tls.Config and
// tlsserve.CertSource.
func (h *Holder) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return h.held.Load().cert, nil
}

// Ready reports whether a real, unexpired certificate is held. Use it as a
// readiness check (public-certificate): under start-first the old task keeps
// serving until the new one is ready.
func (h *Holder) Ready() bool {
	c := h.held.Load()
	return c.real && h.now().Before(c.notAfter)
}

// Serial is the held certificate's serial (lower-case hex), or "" for the
// placeholder.
func (h *Holder) Serial() string {
	if c := h.held.Load(); c.real {
		return c.serial
	}
	return ""
}

// Refresh asks Run to fetch now.
func (h *Holder) Refresh() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Run fetches at start, at the deadline and when asked, until ctx ends.
func (h *Holder) Run(ctx context.Context) {
	backoff := firstBackoff
	due := true
	for {
		if due {
			if err := h.Fetch(ctx); err != nil {
				h.report(err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, maxBackoff)
				continue
			}
			h.report(nil)
			backoff = firstBackoff
			due = false
		}
		wait := h.untilDeadline()
		select {
		case <-ctx.Done():
			return
		case <-h.wake:
		case <-time.After(wait):
		}
		due = true
	}
}

// untilDeadline is the wait until notAfter − RenewBefore, or an hour once
// that has passed (qits-certificates has no newer certificate yet).
func (h *Holder) untilDeadline() time.Duration {
	c := h.held.Load()
	if !c.real {
		return afterDeadline
	}
	wait := c.notAfter.Add(-RenewBefore).Sub(h.now())
	if wait <= 0 {
		return afterDeadline
	}
	return wait
}

func (h *Holder) report(err error) {
	switch {
	case err != nil && !h.failing:
		h.failing = true
		h.log().Warn("the public certificate could not be fetched; keeping what is held. Said once until a fetch succeeds.",
			"url", redactURL(h.url), "error", err, "ready", h.Ready())
	case err == nil && h.failing:
		h.failing = false
		h.log().Info("the public certificate can be fetched again", "url", redactURL(h.url))
	}
}

// Fetch asks API A1 once and takes a newer certificate. A 304 keeps the one
// held. After a 401 it gets a new bearer and asks once more.
func (h *Holder) Fetch(ctx context.Context) error {
	client, err := h.client()
	if err != nil {
		return err
	}
	tokens := h.opts.Tokens
	current := h.held.Load()
	etag := ""
	if current.real {
		etag = current.serial
	}
	status, answer, err := fetchCall(ctx, client, h.url, tokens, etag)
	if status == http.StatusUnauthorized {
		if inv, ok := tokens.(invalidator); ok {
			inv.Invalidate()
			status, answer, err = fetchCall(ctx, client, h.url, tokens, etag)
		}
	}
	if err != nil {
		return err
	}
	switch status {
	case http.StatusNotModified:
		if !current.real {
			return errors.New("tlscert: 304 while no certificate is held")
		}
		return nil
	case http.StatusOK:
	case http.StatusServiceUnavailable:
		return errors.New("tlscert: qits-certificates holds no certificate yet")
	default:
		return fmt.Errorf("tlscert: GET %s answered %d", redactURL(h.url), status)
	}
	if answer.Kind != "" && answer.Kind != "public" {
		return fmt.Errorf("tlscert: the answer is a %q certificate, not public", answer.Kind)
	}
	chain := answer.Chain
	if strings.TrimSpace(chain) == "" {
		chain = answer.Certificate
	}
	got, err := build([]byte(chain), []byte(answer.Key), answer.Serial)
	if err != nil {
		return err
	}
	return h.take(got)
}

// take swaps in got unless the held certificate is real, unexpired and
// lives at least as long.
func (h *Holder) take(got *held) error {
	current := h.held.Load()
	if current.real && got.serial == current.serial {
		return nil
	}
	if current.real && h.now().Before(current.notAfter) && got.notAfter.Before(current.notAfter) {
		h.log().Warn("qits-certificates answered a certificate that ends before the one held; keeping the held one",
			"held", current.serial, "answered", got.serial)
		return nil
	}
	h.held.Store(got)
	h.log().Info("public certificate swapped in", "serial", got.serial, "previous", current.serial, "notAfter", got.notAfter)
	return nil
}

func (h *Holder) client() (*http.Client, error) {
	if h.opts.Client != nil {
		return h.opts.Client, nil
	}
	var pool *x509.CertPool
	if h.opts.Anchors != nil {
		pool = h.opts.Anchors.Pool()
	} else {
		var err error
		if pool, err = x509.SystemCertPool(); err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if env := os.Getenv("QITS_TRUST_ANCHORS"); env != "" {
			pool.AppendCertsFromPEM([]byte(env))
		}
	}
	allowed := append([]string{defaultOrigin()}, h.opts.AllowedHosts...)
	u, _ := url.Parse(h.url)
	if !BearerAllowed(u, "", allowed) {
		return nil, fmt.Errorf("tlscert: %s is not a platform host; the bearer is not sent there", redactURL(h.url))
	}
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// answer is API A1's 200 body.
type answer struct {
	Kind        string   `json:"kind"`
	Serial      string   `json:"serial"`
	Names       []string `json:"names"`
	Certificate string   `json:"certificate"`
	Chain       string   `json:"chain"`
	Key         string   `json:"key"`
}

// fetchCall is the request: GET url with the bearer and If-None-Match.
func fetchCall(ctx context.Context, client *http.Client, u string, tokens TokenSource, serial string) (int, *answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("tlscert: the address %s is not usable", redactURL(u))
	}
	tok, err := tokens.Token(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("tlscert: no bearer: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if serial != "" {
		req.Header.Set("If-None-Match", `"`+serial+`"`)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("tlscert: GET %s: %w", redactURL(u), err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
		return res.StatusCode, nil, nil
	}
	var a answer
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&a); err != nil {
		// Never wrap the decoder's error: it may quote the key.
		return res.StatusCode, nil, errors.New("tlscert: the answer is not the certificate JSON")
	}
	return res.StatusCode, &a, nil
}

// build makes a held certificate from a PEM chain and key. The key must match
// the leaf, and the serial, when given, must be the leaf's.
func build(chain, key []byte, serial string) (*held, error) {
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		// tls's error names no key material.
		return nil, fmt.Errorf("tlscert: the certificate and key do not load: %w", err)
	}
	leaf := pair.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, fmt.Errorf("tlscert: the leaf does not parse: %w", err)
		}
		pair.Leaf = leaf
	}
	own := strings.ToLower(leaf.SerialNumber.Text(16))
	if serial = strings.ToLower(strings.Trim(serial, `" `)); serial != "" && serial != own {
		return nil, fmt.Errorf("tlscert: the answer names serial %s and the certificate is %s", serial, own)
	}
	names := make([]string, 0, len(leaf.DNSNames))
	for _, n := range leaf.DNSNames {
		names = append(names, strings.ToLower(n))
	}
	return &held{cert: &pair, serial: own, names: names, notAfter: leaf.NotAfter, real: true}, nil
}

// placeholder is an in-memory self-signed certificate, so a listener can
// bind before any real certificate is held.
func placeholder(served []string, now time.Time) (*held, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	names := served
	if len(names) == 0 {
		names = []string{placeholderName}
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "qits placeholder: no public certificate yet"},
		DNSNames:     names,
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(24 * time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, _ := x509.ParseCertificate(der)
	return &held{cert: &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, notAfter: leaf.NotAfter}, nil
}

// HandleEvent acts on a CertificateIssued or CertificateExpiring payload
// (E1, E2) and ignores every other name. It never fetches itself: it asks
// Run to, so a slow API never holds the event listener.
func (h *Holder) HandleEvent(name string, payload []byte) error {
	switch name {
	case EventIssued:
		var e struct {
			Kind   string   `json:"kind"`
			Serial string   `json:"serial"`
			Names  []string `json:"names"`
		}
		if err := json.Unmarshal(payload, &e); err != nil {
			return fmt.Errorf("tlscert: %s does not decode: %w", name, err)
		}
		if e.Kind != "public" {
			return nil
		}
		if h.wants(strings.ToLower(e.Serial), e.Names) {
			h.Refresh()
		}
	case EventExpiring:
		var e struct {
			Kind          string `json:"kind"`
			Serial        string `json:"serial"`
			CurrentSerial string `json:"currentSerial"`
		}
		if err := json.Unmarshal(payload, &e); err != nil {
			return fmt.Errorf("tlscert: %s does not decode: %w", name, err)
		}
		current := h.held.Load()
		if e.Kind == "public" && current.real && strings.EqualFold(e.Serial, current.serial) &&
			e.CurrentSerial != "" && !strings.EqualFold(e.CurrentSerial, current.serial) {
			h.Refresh()
		}
	}
	return nil
}

// wants applies the SAN rule to a new certificate's serial and names.
func (h *Holder) wants(serial string, names []string) bool {
	current := h.held.Load()
	if !current.real {
		return true
	}
	if serial == current.serial {
		return false
	}
	if len(h.served) == 0 {
		return true
	}
	for _, host := range h.served {
		if !Covers(current.names, host) && Covers(names, host) {
			return true
		}
	}
	return false
}

// Covers reports whether a certificate with these DNS names covers host: an
// exact name, or a wildcard *.<rest> for exactly one label in front of rest.
func Covers(names []string, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, n := range names {
		n = strings.ToLower(n)
		if n == host {
			return true
		}
		if rest, ok := strings.CutPrefix(n, "*."); ok {
			if label, tail, found := strings.Cut(host, "."); found && label != "" && tail == rest {
				return true
			}
		}
	}
	return false
}

// redactURL prints a URL without its user information.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(an address that does not parse)"
	}
	return u.Redacted()
}
