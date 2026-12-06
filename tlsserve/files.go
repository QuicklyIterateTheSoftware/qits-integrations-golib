package tlsserve

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The variables the deployer sets for `tls: wildcard`.
const (
	EnvCertFile = "QITS_TLS_CERT_FILE"
	EnvKeyFile  = "QITS_TLS_KEY_FILE"
)

// DefaultReload is how often Files checks the files for a change.
const DefaultReload = time.Minute

// Files is a CertSource that reads a PEM certificate chain and key from
// files, and loads them again when either file changes. A file swapped
// through a symlink counts as changed. A pair that does not load is logged
// and the pair held is kept.
type Files struct {
	// Every is the check interval for Run; DefaultReload when zero.
	Every time.Duration
	// Log defaults to slog.Default().
	Log *slog.Logger

	certFile, keyFile string
	cert              atomic.Pointer[tls.Certificate]
	mu                sync.Mutex
	stamp             [2]stamp
}

// stamp is what tells a file apart from the one loaded: the path the name
// resolves to (a moved `current` symlink names other files), the inode,
// size and modification time. Each alone can repeat: a new version may
// have the same size and time, and a deleted file's inode can be reused.
type stamp struct {
	real string
	info os.FileInfo
}

// FileSource loads the pair now and returns a source that keeps it current.
func FileSource(certFile, keyFile string) (*Files, error) {
	f := &Files{certFile: certFile, keyFile: keyFile}
	if _, err := f.Reload(); err != nil {
		return nil, err
	}
	return f, nil
}

// FileSourceFromEnv is FileSource for QITS_TLS_CERT_FILE and
// QITS_TLS_KEY_FILE. With neither set it returns nil and no error: the
// service has no `tls: wildcard` and serves plain HTTP as before.
func FileSourceFromEnv() (*Files, error) {
	cert, key := strings.TrimSpace(os.Getenv(EnvCertFile)), strings.TrimSpace(os.Getenv(EnvKeyFile))
	switch {
	case cert == "" && key == "":
		return nil, nil
	case cert == "" || key == "":
		return nil, fmt.Errorf("tlsserve: %s and %s must be set together", EnvCertFile, EnvKeyFile)
	}
	return FileSource(cert, key)
}

// GetCertificate returns the pair held.
func (f *Files) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if c := f.cert.Load(); c != nil {
		return c, nil
	}
	return nil, errors.New("tlsserve: no certificate loaded")
}

// Reload loads the pair when either file changed since the last load, and
// says whether it did. On an error the pair held stays.
func (f *Files) Reload() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var now [2]stamp
	for i, name := range []string{f.certFile, f.keyFile} {
		real, err := filepath.EvalSymlinks(name)
		if err != nil {
			return false, fmt.Errorf("tlsserve: %w", err)
		}
		fi, err := os.Stat(real)
		if err != nil {
			return false, fmt.Errorf("tlsserve: %w", err)
		}
		now[i] = stamp{real: real, info: fi}
	}
	if f.cert.Load() != nil && same(now[0], f.stamp[0]) && same(now[1], f.stamp[1]) {
		return false, nil
	}
	pair, err := tls.LoadX509KeyPair(f.certFile, f.keyFile)
	if err != nil {
		return false, fmt.Errorf("tlsserve: the certificate in %s and %s does not load: %w", f.certFile, f.keyFile, err)
	}
	f.cert.Store(&pair)
	f.stamp = now
	if pair.Leaf != nil {
		f.log().Info("server certificate loaded", "file", f.certFile, "serial", pair.Leaf.SerialNumber.Text(16), "notAfter", pair.Leaf.NotAfter)
	}
	return true, nil
}

// Run checks the files every Every until ctx ends.
func (f *Files) Run(ctx context.Context) {
	every := f.Every
	if every <= 0 {
		every = DefaultReload
	}
	t := time.NewTicker(every)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		_, err := f.Reload()
		switch {
		case err != nil && !failing:
			failing = true
			f.log().Warn("the certificate files do not load; keeping the certificate held. Said once until they load.", "error", err)
		case err == nil && failing:
			failing = false
		}
	}
}

func (f *Files) log() *slog.Logger {
	if f.Log != nil {
		return f.Log
	}
	return slog.Default()
}

func same(a, b stamp) bool {
	return a.info != nil && b.info != nil && a.real == b.real && os.SameFile(a.info, b.info) &&
		a.info.ModTime().Equal(b.info.ModTime()) && a.info.Size() == b.info.Size()
}
