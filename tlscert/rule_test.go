package tlscert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// issueTemporary is qits-certificates' temporary certificate: issued by the
// platform CA, which the issuer's CN names.
func issueTemporary(t *testing.T, serial int64, notAfter time.Time, names ...string) issued {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "qits platform CA dev 2026-12", Organization: []string{"qits"}},
		DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	return issued{serial, names, notAfter,
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))}
}

// handshake opens a TLS connection to addr and returns the served serial.
func handshake(t *testing.T, addr string) string {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, ServerName: "ci.qits.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Text(16)
}

// Acceptance criteria 1 and 4 (Go): one listener, never restarted, serves
// the new certificate on the next handshake.
func TestANewHandshakeGetsTheNewCertificateWithoutARestart(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t, "x.ci.qits.example.test")
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: h.GetCertificate})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { _ = c.(*tls.Conn).Handshake(); _ = c.Close() }(c)
		}
	}()
	if got := handshake(t, ln.Addr().String()); got != "1" {
		t.Fatalf("served %s", got)
	}
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test", "*.ci.qits.example.test"))
	// It covers the served name, which the held one does not.
	_ = h.HandleEvent(EventIssued, []byte(`{"kind":"public","serial":"2","names":["*.qits.example.test","*.ci.qits.example.test"]}`))
	eventually(t, "the new serial on a new handshake", func() bool { return handshake(t, ln.Addr().String()) == "2" })
}

// Acceptance criterion 2: a newer certificate that a fetch brings (start,
// poll, someone else's event) is not taken when the held one covers every
// served name and is not due.
func TestACoveredNewerCertificateFromAFetchIsIgnored(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t, "ci.qits.example.test")
	if err := h.Fetch(context.Background()); err != nil || h.Serial() != "1" {
		t.Fatalf("err %v serial %s", err, h.Serial())
	}
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test", "*.newproject.example.test"))
	if err := h.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.Serial() != "1" {
		t.Fatalf("took %s, which adds no served name", h.Serial())
	}
}

// Acceptance criterion 3: within 7 days of notAfter the next certificate is
// taken even though it adds no served name.
func TestADueCertificateIsReplacedEvenWhenCovered(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(RenewBefore-time.Hour), "*.qits.example.test"))
	h := f.holder(t, "ci.qits.example.test")
	_ = h.Fetch(context.Background())
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test"))
	if err := h.Fetch(context.Background()); err != nil || h.Serial() != "2" {
		t.Fatalf("err %v serial %s", err, h.Serial())
	}
}

func TestTheDeadlineFetchTakesACoveredCertificate(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 1, time.Now().Add(RenewBefore+1500*time.Millisecond), "*.qits.example.test"))
	h := f.holder(t, "ci.qits.example.test")
	run(t, h)
	eventually(t, "first", func() bool { return h.Serial() == "1" })
	f.set(issue(t, 2, time.Now().Add(90*24*time.Hour), "*.qits.example.test"))
	eventually(t, "the deadline fetch", func() bool { return h.Serial() == "2" })
}

func TestAfterASwapRunAcknowledgesTheNewSerial(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 0xa2, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t)
	run(t, h)
	eventually(t, "a 304 for the new serial", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Contains(f.asked, `"a2"`)
	})
}

func TestATemporaryCertificateGivesWayToAPublicOne(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issueTemporary(t, 0x7e, time.Now().Add(14*24*time.Hour), "*.qits.example.test"))
	h := f.holder(t, "ci.qits.example.test")
	_ = h.Fetch(context.Background())
	if h.Serial() != "7e" || !h.held.Load().temporary {
		t.Fatalf("serial %s temporary %v", h.Serial(), h.held.Load().temporary)
	}
	// An event for a covered public certificate is wanted while a temporary one is held.
	if !h.wants("1e", []string{"*.qits.example.test"}) {
		t.Fatal("a public certificate is not wanted over the temporary one")
	}
	// Public, covering the same names, ending earlier: still taken.
	f.set(issue(t, 0x1e, time.Now().Add(10*24*time.Hour), "*.qits.example.test"))
	_ = h.Fetch(context.Background())
	if h.Serial() != "1e" {
		t.Fatalf("serial %s", h.Serial())
	}
	// A temporary one never replaces a public one.
	f.set(issueTemporary(t, 0x7f, time.Now().Add(14*24*time.Hour), "*.qits.example.test", "*.new.example.test"))
	_ = h.Fetch(context.Background())
	if h.Serial() != "1e" {
		t.Fatalf("a temporary certificate replaced the public one: %s", h.Serial())
	}
}

func TestTheFilesAreReadFromTheOptions(t *testing.T) {
	clearEnv(t)
	c := issue(t, 0xf1, time.Now().Add(60*24*time.Hour), "*.qits.example.test")
	handOver(t, c.chainPEM, c.keyPE, "")
	cert, key := filepath.Clean(getenv(t, EnvCertFile)), filepath.Clean(getenv(t, EnvKeyFile))
	clearEnv(t)
	h, err := New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c", Tokens: token{}, ServedHosts: []string{}, CertFile: cert, KeyFile: key})
	if err != nil || h.Serial() != "f1" {
		t.Fatalf("err %v serial %q", err, h.Serial())
	}
	// A missing file refuses the start, even with StartWithoutFiles.
	_, err = New(Options{StartWithoutFiles: true, URL: "https://x.qits.example.test/c", Tokens: token{}, ServedHosts: []string{}, CertFile: cert + ".gone", KeyFile: key})
	if err == nil || !strings.Contains(err.Error(), EnvCertFile+" names "+cert+".gone") {
		t.Fatalf("a missing file: %v", err)
	}
}

func getenv(t *testing.T, name string) string {
	t.Helper()
	v, ok := os.LookupEnv(name)
	if !ok || v == "" {
		t.Fatalf("%s is not set", name)
	}
	return v
}
