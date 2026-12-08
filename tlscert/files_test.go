package tlscert

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Declared files that do not work stop the service (owner rule: no
// fallback); the error names the variable and the path. The placeholder is
// only for a service that names no file and asked for it.

func newFromEnv(opts Options) (*Holder, error) {
	opts.URL, opts.Tokens, opts.ServedHosts = "https://x.qits.example.test/c", token{}, []string{}
	return New(opts)
}

func mustRefuse(t *testing.T, opts Options, want ...string) {
	t.Helper()
	h, err := newFromEnv(opts)
	if err == nil {
		t.Fatalf("started with %v", h.held.Load().serial)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("%q does not say %q", err, w)
		}
	}
}

func TestHalfAPairRefusesTheStart(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvCertFile, "/run/secrets/qits-tls.crt")
	mustRefuse(t, Options{StartWithoutFiles: true}, EnvCertFile, "/run/secrets/qits-tls.crt", EnvKeyFile)
	clearEnv(t)
	t.Setenv(EnvKeyFile, "/run/secrets/qits-tls.key")
	mustRefuse(t, Options{StartWithoutFiles: true}, EnvKeyFile, "/run/secrets/qits-tls.key", EnvCertFile)
}

func TestAMissingFileRefusesTheStart(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0x51, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	handOver(t, c.chainPEM, c.keyPE, "")
	gone := filepath.Join(t.TempDir(), "gone.key")
	t.Setenv(EnvKeyFile, gone)
	mustRefuse(t, Options{}, EnvKeyFile+" names "+gone, "cannot be read")
}

func TestAnUnusablePairRefusesTheStart(t *testing.T) {
	clearEnv(t)
	one := issue(t, 0x52, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	other := issue(t, 0x53, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	handOver(t, one.chainPEM, other.keyPE, "")
	cert, key := os.Getenv(EnvCertFile), os.Getenv(EnvKeyFile)
	mustRefuse(t, Options{}, EnvCertFile+" ("+cert+")", EnvKeyFile+" ("+key+")", "not a usable certificate pair")

	handOver(t, "not a certificate", other.keyPE, "")
	mustRefuse(t, Options{}, os.Getenv(EnvCertFile), "not a usable certificate pair")
}

func TestAnExpiredPairRefusesTheStart(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0x54, time.Now().Add(-time.Minute), "*.qits.example.test")
	handOver(t, c.chainPEM, c.keyPE, "")
	mustRefuse(t, Options{}, os.Getenv(EnvCertFile), "not valid now")
}

func TestNoFilesNeedsStartWithoutFiles(t *testing.T) {
	clearEnv(t)
	mustRefuse(t, Options{}, EnvCertFile, EnvKeyFile, "StartWithoutFiles")
	h, err := newFromEnv(Options{StartWithoutFiles: true})
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready() || h.Serial() != "" {
		t.Fatal("the placeholder counts as ready")
	}
}
