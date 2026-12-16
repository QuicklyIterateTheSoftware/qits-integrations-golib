// Package tlscert holds the platform's public certificate in memory and keeps
// it current from qits-certificates (qits-3258). *Holder implements
// tlsserve.CertSource: pass it as tlsserve.Options.Source.
//
// Boot order, so a listener binds at once and serves a real certificate as
// early as it can:
//
//  1. the files the deployer hands over for `tls: wildcard`
//     (QITS_TLS_CERT_FILE, QITS_TLS_KEY_FILE: /run/secrets/qits-tls.crt|key);
//  2. a fetch from qits-certificates (API A1, by its host name on 443), with backoff from
//     1 s doubling to 30 s;
//  3. only when no file is named and the service asked for it
//     (Options.StartWithoutFiles): a self-signed placeholder until the
//     first fetch, and Ready() false.
//
// When either file variable is set, both files must be readable and a usable
// pair, or New returns an error that names the variable and the path: the
// service must not start. There is no fallback.
//
// A new certificate is fetched at notAfter − 7 days (hourly after that while
// qits-certificates still has no newer one), and when HandleEvent hears that
// one is needed (CertificateIssued, CertificateExpiring).
//
// A fetched certificate is swapped in only when (the SAN rule of qits-3258):
//
//   - nothing usable is held (the placeholder, or an expired certificate);
//   - the held one is the temporary one (platform CA) and the new one is
//     public, or ends later;
//   - the held one is within 7 days of its notAfter; or
//   - a name this service serves (QITS_SERVED_HOSTS) is not covered by the
//     held certificate and is by the new one. Without served names every
//     newer certificate is taken.
//
// Otherwise it is ignored, and so is any certificate that ends earlier or
// is temporary while a public one is held.
//
// The fetch is GET with the service's bearer and If-None-Match "<serial>",
// over TLS checked against the platform anchors. A certificate is swapped in
// with an atomic pointer: the next handshake gets it, with no restart. Run
// then asks once more with the new serial: that 304 tells qits-certificates
// this holder took it, which ends its CertificateExpiring warnings.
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

// The deployer's variables for `tls: wildcard` (qits-3258, D1). The
// certificate and key are files (swarm secrets), never variables.
const (
	EnvCertFile    = "QITS_TLS_CERT_FILE"
	EnvKeyFile     = "QITS_TLS_KEY_FILE"
	EnvSerial      = "QITS_RESOURCE_CERTIFICATE_SERIAL"
	EnvServedHosts = "QITS_SERVED_HOSTS"
)

// The settings for where the certificates API is, as the Java client's
// qits.certificates.client.url. Options win over them; unset, DefaultURL()
// holds. A test points the holder at a fake with them, so a service needs no
// variable of its own for that.
const (
	// EnvURL is API A1's URL. It must be https.
	EnvURL = "QITS_CERTIFICATES_CLIENT_URL"
	// EnvAllowedHosts are further origins that may get the bearer,
	// comma-separated, added to Options.AllowedHosts.
	EnvAllowedHosts = "QITS_CERTIFICATES_CLIENT_ALLOWED_HOSTS"
)

// platformCA starts the issuer CN of qits-certificates' temporary
// certificate, the one it serves until a Let's Encrypt one is held.
const platformCA = "qits platform CA"

// maxFile bounds a read of the deployer's files.
const maxFile = 1 << 20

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

// DefaultURL is the certificates API A1 by the service host name, on the one
// TLS port qits-certificates serves (qits-3607):
// https://certificates.qits.<QITS_DOMAIN>/certificates/api/public-certificate,
// or "" without QITS_DOMAIN. Until a public certificate exists that port
// serves a platform-CA certificate for the same name, which the holder's
// client trusts through the platform anchors.
func DefaultURL() string {
	d := strings.Trim(strings.TrimSpace(os.Getenv("QITS_DOMAIN")), ".")
	if d == "" {
		return ""
	}
	return "https://certificates.qits." + d + "/certificates/api/public-certificate"
}

// Options configure New.
type Options struct {
	// URL of API A1; QITS_CERTIFICATES_CLIENT_URL, else DefaultURL(), when
	// empty. It must be https.
	URL string
	// Tokens gives the bearer: a qits:system token of the service's own
	// application principal. Required.
	Tokens TokenSource
	// Anchors checks the API's server certificate. Nil: the system roots
	// plus QITS_TRUST_ANCHORS.
	Anchors AnchorPool
	// ServedHosts are the names the service serves; QITS_SERVED_HOSTS when nil.
	ServedHosts []string
	// CertFile and KeyFile are the deployer's PEM files, read once at New;
	// QITS_TLS_CERT_FILE and QITS_TLS_KEY_FILE when empty. When either is
	// named, both must load, or New fails.
	CertFile, KeyFile string
	// StartWithoutFiles lets New start with a placeholder (Ready false) when
	// no file is named, for a service the deployer hands no files that
	// fetches its certificate. Without it, New fails when no file is named.
	StartWithoutFiles bool
	// AllowedHosts are further origins that may get the bearer, with those in
	// QITS_CERTIFICATES_CLIENT_ALLOWED_HOSTS. https under qits.$QITS_DOMAIN,
	// the default URL's origin among them, always may.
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
	allowed []string
	served  []string
	held    atomic.Pointer[held]
	wake    chan struct{}
	failing bool
}

type held struct {
	cert      *tls.Certificate
	serial    string
	names     []string
	notAfter  time.Time
	real      bool
	temporary bool
}

// New returns a Holder that holds the deployer's certificate, or the
// placeholder when no file is named and Options.StartWithoutFiles is set. It
// fails when the files are named and do not load: the service must not
// start. It fetches nothing yet: Run does.
func New(opts Options) (*Holder, error) {
	u := opts.URL
	if u == "" {
		u = strings.TrimSpace(os.Getenv(EnvURL))
	}
	if u == "" {
		u = DefaultURL()
	}
	if u != "" {
		parsed, err := url.Parse(u)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return nil, fmt.Errorf("tlscert: %s is not an https URL; the answer carries the private key", redactURL(u))
		}
	}
	if opts.Tokens == nil {
		return nil, errors.New("tlscert: the certificates API needs the service's bearer (Options.Tokens)")
	}
	served := opts.ServedHosts
	if served == nil {
		served = strings.Split(os.Getenv(EnvServedHosts), ",")
	}
	h := &Holder{opts: opts, url: u, wake: make(chan struct{}, 1)}
	h.allowed = append([]string(nil), opts.AllowedHosts...)
	for _, a := range strings.Split(os.Getenv(EnvAllowedHosts), ",") {
		if a = strings.TrimSpace(a); a != "" {
			h.allowed = append(h.allowed, a)
		}
	}
	for _, s := range served {
		if s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ".")); s != "" {
			h.served = append(h.served, s)
		}
	}
	certFile, keyFile := opts.CertFile, opts.KeyFile
	if certFile == "" {
		certFile = strings.TrimSpace(os.Getenv(EnvCertFile))
	}
	if keyFile == "" {
		keyFile = strings.TrimSpace(os.Getenv(EnvKeyFile))
	}
	switch {
	case certFile == "" && keyFile == "":
		if !opts.StartWithoutFiles {
			return nil, fmt.Errorf("tlscert: neither %s nor %s is set, and Options.StartWithoutFiles is not: there is no certificate to serve", EnvCertFile, EnvKeyFile)
		}
		if u == "" {
			return nil, errNoURL()
		}
		p, err := placeholder(h.served, h.now())
		if err != nil {
			return nil, err
		}
		h.held.Store(p)
		h.log().Info("no certificate files are named; serving a placeholder until the first fetch")
	case certFile == "":
		return nil, fmt.Errorf("tlscert: %s is set (%s), but %s is not; refusing to start with half a certificate pair", EnvKeyFile, keyFile, EnvCertFile)
	case keyFile == "":
		return nil, fmt.Errorf("tlscert: %s is set (%s), but %s is not; refusing to start with half a certificate pair", EnvCertFile, certFile, EnvKeyFile)
	default:
		got, err := fromFiles(certFile, keyFile, strings.TrimSpace(os.Getenv(EnvSerial)), h.now())
		if err != nil {
			return nil, err
		}
		h.held.Store(got)
		h.log().Info("public certificate taken from the deployment", "serial", got.serial, "notAfter", got.notAfter)
		if u == "" {
			h.log().Error(errNoURL().Error() + "; serving the deployment's certificate, never fetching a newer one")
		}
	}
	return h, nil
}

// errNoURL: neither the setting nor QITS_DOMAIN names the certificates API.
// Fatal only without the deployer's files (qits-3992): with them the service
// serves their certificate and fetches nothing, as the Java client does.
func errNoURL() error {
	return fmt.Errorf("tlscert: neither %s nor QITS_DOMAIN is set: there is no certificates API to fetch from", EnvURL)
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
// After a swap it asks once more with the new serial, which acknowledges it.
func (h *Holder) Run(ctx context.Context) {
	if h.url == "" {
		<-ctx.Done() // nothing to fetch from; New said so
		return
	}
	backoff := firstBackoff
	due := true
	acked := true
	for {
		if due {
			before := h.held.Load()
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
			if h.held.Load() != before && acked {
				acked = false
				continue
			}
			acked = true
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
	if h.url == "" {
		return errNoURL()
	}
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
	got.temporary = got.temporary || answer.Temporary
	h.take(got)
	return nil
}

// take swaps in got when accept says so.
func (h *Holder) take(got *held) {
	current := h.held.Load()
	ok, why := h.accept(current, got)
	switch {
	case ok:
		h.held.Store(got)
		h.log().Info("public certificate swapped in", "serial", got.serial, "previous", current.serial,
			"notAfter", got.notAfter, "why", why)
	case why != "":
		h.log().Info("a newer public certificate is not taken", "held", current.serial, "answered", got.serial, "why", why)
	}
}

// accept is the SAN rule (see the package comment). It returns whether got
// replaces current, and why; "" when got is the held certificate.
func (h *Holder) accept(current, got *held) (bool, string) {
	now := h.now()
	switch {
	case current.real && got.serial == current.serial:
		return false, ""
	case !current.real || !now.Before(current.notAfter):
		return true, "nothing usable is held"
	case current.temporary && !got.temporary:
		return true, "a public certificate replaces the temporary one"
	case !got.notAfter.After(current.notAfter):
		return false, "it ends no later than the held one"
	case current.temporary:
		return true, "a temporary certificate that ends later"
	case got.temporary:
		return false, "it is temporary and a public one is held"
	case h.due(current):
		return true, "the held certificate ends within 7 days"
	case len(h.served) == 0:
		return true, "no served names are known"
	}
	for _, host := range h.served {
		if !Covers(current.names, host) && Covers(got.names, host) {
			return true, "it covers " + host + ", which the held one does not"
		}
	}
	return false, "the held certificate covers every served name"
}

// due reports whether c is within RenewBefore of its notAfter.
func (h *Holder) due(c *held) bool {
	return !h.now().Before(c.notAfter.Add(-RenewBefore))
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
	u, _ := url.Parse(h.url)
	if !BearerAllowed(u, "", h.allowed) {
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
	Temporary   bool     `json:"temporary"`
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
	temporary := strings.HasPrefix(leaf.Issuer.CommonName, platformCA)
	return &held{cert: &pair, serial: own, names: names, notAfter: leaf.NotAfter, real: true, temporary: temporary}, nil
}

// fromFiles builds a held certificate from the deployer's PEM files. Its
// errors name the variables and the paths, never the content.
func fromFiles(certFile, keyFile, serial string, now time.Time) (*held, error) {
	chain, err := readCapped(certFile)
	if err != nil {
		return nil, fmt.Errorf("tlscert: %s names %s, which %s; refusing to start", EnvCertFile, certFile, err)
	}
	key, err := readCapped(keyFile)
	if err != nil {
		return nil, fmt.Errorf("tlscert: %s names %s, which %s; refusing to start", EnvKeyFile, keyFile, err)
	}
	got, err := build(chain, key, serial)
	if err == nil {
		if leaf := got.cert.Leaf; now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
			err = fmt.Errorf("it is not valid now (%s to %s)", leaf.NotBefore.Format(time.RFC3339), leaf.NotAfter.Format(time.RFC3339))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("tlscert: %s (%s) and %s (%s) are not a usable certificate pair: %w; refusing to start",
			EnvCertFile, certFile, EnvKeyFile, keyFile, err)
	}
	return got, nil
}

// readCapped reads a file of at most maxFile bytes. Its error says what is
// wrong, without the path or the content.
func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot be read")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, errors.New("cannot be read")
	}
	if len(b) > maxFile {
		return nil, fmt.Errorf("is longer than %d bytes", maxFile)
	}
	return b, nil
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

// wants applies the SAN rule to a new certificate's serial and names, as
// far as an event tells them: a fetch decides again on what it gets.
func (h *Holder) wants(serial string, names []string) bool {
	current := h.held.Load()
	if !current.real {
		return true
	}
	if serial == current.serial {
		return false
	}
	if current.temporary || h.due(current) || len(h.served) == 0 {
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
