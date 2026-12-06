// Package tlsserve serves a service's handler on HTTPS itself, so a client
// reaches it without the platform edge (qits-3260).
//
// Serve runs two listeners:
//
//   - TLS on :443 with the certificate a CertSource gives per handshake, HTTP/2
//     offered. A request whose Host is not one of the service's names gets 421
//     Misdirected Request, so a coalesced HTTP/2 connection never reaches the
//     wrong service.
//   - Plain HTTP on :8080. While the service's ingress is "edge" (the default)
//     it serves everything, because the edge still proxies to it. With
//     "direct" it serves only the health paths the deployer probes.
//
// On shutdown it keeps serving for ShutdownDelay (keep-alive off, so pooled
// clients reconnect to the next task), then drains for at most Linger.
//
// The certificate comes from a CertSource: FileSource reads the PEM files the
// deployer mounts for `tls: wildcard` (QITS_TLS_CERT_FILE, QITS_TLS_KEY_FILE)
// and reloads them on change; package tlscert (qits-3258) fetches it from
// qits-certificates and holds it in memory.
//
// Go's server reads no X-Forwarded-* header, so a client cannot forge the
// host or scheme a handler sees.
package tlsserve

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// CertSource gives the server certificate for each handshake.
// tls.Config.GetCertificate has the same signature.
type CertSource interface {
	GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

// The values of Options.Ingress, as `ingress:` in deployments.yml.
const (
	IngressEdge   = "edge"
	IngressDirect = "direct"
)

// Defaults.
const (
	DefaultTLSAddr       = ":443"
	DefaultPlainAddr     = ":8080"
	DefaultShutdownDelay = 5 * time.Second
	DefaultLinger        = 20 * time.Second
)

// Options configure Serve. The zero value serves plain HTTP on :8080 only,
// which is what a service did before it adopted this package.
type Options struct {
	// Source gives the certificate. Nil (also a nil *Files): no TLS listener.
	Source CertSource
	// TLSAddr is the TLS listen address; DefaultTLSAddr when empty.
	TLSAddr string
	// PlainAddr is the plain listen address; DefaultPlainAddr when empty.
	PlainAddr string
	// Ingress is "edge" (default) or "direct". With "direct" the plain
	// listener answers health paths only and 404 for everything else.
	Ingress string
	// HealthPaths are path prefixes the plain listener always serves. Empty:
	// any path that is or ends in /q/health, or has /q/health/ in it
	// (/q/health/ready, /githost/q/health/live).
	HealthPaths []string
	// Hosts are the names the service serves. A TLS request for another Host
	// gets 421. Empty: QITS_SERVED_HOSTS (comma list); empty again: no check.
	Hosts []string
	// ShutdownDelay is how long the listeners keep accepting after ctx ends;
	// DefaultShutdownDelay when zero, none when negative.
	ShutdownDelay time.Duration
	// Linger bounds the drain of running requests; DefaultLinger when zero.
	Linger time.Duration
	// ReadHeaderTimeout; 30 s when zero.
	ReadHeaderTimeout time.Duration
	// Log defaults to slog.Default().
	Log *slog.Logger
	// TLSListener and PlainListener replace the addresses, for tests.
	TLSListener, PlainListener net.Listener
}

// runner is a CertSource that keeps itself current (FileSource, tlscert).
type runner interface{ Run(ctx context.Context) }

// Serve serves handler until ctx ends, then shuts down as described above.
// When the source has a Run(ctx) method, Serve runs it; do not run it again.
// It returns nil after a clean shutdown, or the first listener error.
func Serve(ctx context.Context, handler http.Handler, opts Options) error {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	rht := opts.ReadHeaderTimeout
	if rht == 0 {
		rht = 30 * time.Second
	}
	if f, ok := opts.Source.(*Files); ok && f == nil {
		opts.Source = nil // FileSourceFromEnv found no tls: wildcard
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var servers []*http.Server
	var listeners []net.Listener
	var tlsFlags []bool

	plain := &http.Server{Handler: plainHandler(handler, opts), ReadHeaderTimeout: rht}
	pl := opts.PlainListener
	if pl == nil {
		addr := opts.PlainAddr
		if addr == "" {
			addr = DefaultPlainAddr
		}
		var err error
		if pl, err = net.Listen("tcp", addr); err != nil {
			return err
		}
	}
	servers, listeners, tlsFlags = append(servers, plain), append(listeners, pl), append(tlsFlags, false)

	if opts.Source != nil {
		secure := &http.Server{
			Handler:           misdirected(handler, hosts(opts.Hosts)),
			ReadHeaderTimeout: rht,
			TLSConfig: &tls.Config{
				MinVersion:     tls.VersionTLS12,
				GetCertificate: opts.Source.GetCertificate,
				NextProtos:     []string{"h2", "http/1.1"},
			},
		}
		tl := opts.TLSListener
		if tl == nil {
			addr := opts.TLSAddr
			if addr == "" {
				addr = DefaultTLSAddr
			}
			var err error
			if tl, err = net.Listen("tcp", addr); err != nil {
				pl.Close()
				return err
			}
		}
		servers, listeners, tlsFlags = append(servers, secure), append(listeners, tl), append(tlsFlags, true)
		if r, ok := opts.Source.(runner); ok {
			go r.Run(ctx)
		}
	}

	errs := make(chan error, len(servers))
	for i, s := range servers {
		go func() {
			var err error
			if tlsFlags[i] {
				err = s.ServeTLS(listeners[i], "", "")
			} else {
				err = s.Serve(listeners[i])
			}
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			errs <- err
		}()
		log.Info("listening", "addr", listeners[i].Addr().String(), "tls", tlsFlags[i])
	}

	var first error
	select {
	case first = <-errs:
		// A listener failed before shutdown: stop the other one too.
	case <-ctx.Done():
		delay := opts.ShutdownDelay
		if delay == 0 {
			delay = DefaultShutdownDelay
		}
		for _, s := range servers {
			s.SetKeepAlivesEnabled(false)
		}
		if delay > 0 {
			log.Info("shutting down: still serving while clients move to another task", "delay", delay)
			time.Sleep(delay)
		}
	}
	linger := opts.Linger
	if linger == 0 {
		linger = DefaultLinger
	}
	stop, cancelStop := context.WithTimeout(context.Background(), linger)
	defer cancelStop()
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Shutdown(stop); err != nil {
				log.Warn("requests still running at the end of the linger were cut", "error", err)
			}
		}()
	}
	wg.Wait()
	return first
}

// plainHandler serves everything while ingress is edge, else health only.
func plainHandler(next http.Handler, opts Options) http.Handler {
	if !strings.EqualFold(strings.TrimSpace(opts.Ingress), IngressDirect) {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsHealthPath(r.URL.Path, opts.HealthPaths) {
			http.Error(w, "this port answers health probes only; use https", http.StatusNotFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// IsHealthPath reports whether path is a health path: under one of prefixes,
// or, with no prefixes, any path that is or ends in /q/health or holds
// /q/health/.
func IsHealthPath(path string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return strings.HasSuffix(path, "/q/health") || strings.Contains(path, "/q/health/")
	}
	for _, p := range prefixes {
		p = strings.TrimRight(p, "/")
		if p != "" && (path == p || strings.HasPrefix(path, p+"/")) {
			return true
		}
	}
	return false
}

func hosts(configured []string) map[string]bool {
	if len(configured) == 0 {
		configured = strings.Split(os.Getenv("QITS_SERVED_HOSTS"), ",")
	}
	set := map[string]bool{}
	for _, h := range configured {
		if h = normaliseHost(h); h != "" {
			set[h] = true
		}
	}
	return set
}

func normaliseHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(h, ".")
}

// misdirected answers 421 for a Host that is not one of the service's names.
func misdirected(next http.Handler, names map[string]bool) http.Handler {
	if len(names) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !names[normaliseHost(r.Host)] {
			http.Error(w, "this server does not serve that host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}
