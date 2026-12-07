package tlsserve

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer is a log sink a test reads while another goroutine writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServeListensOnTheAddressesItIsGiven(t *testing.T) {
	dir := t.TempDir()
	writePair(t, dir, 11)
	src, _ := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	logged := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, http.NotFoundHandler(), Options{Source: src, PlainAddr: "127.0.0.1:0", TLSAddr: "127.0.0.1:0",
			ShutdownDelay: -1, Log: slog.New(slog.NewTextHandler(logged, nil))})
	}()
	waitFor(t, "both listeners", func() bool { return strings.Count(logged.String(), "listening") == 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "tls=true") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestAnAddressInUseIsAnError(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if err := Serve(context.Background(), http.NotFoundHandler(), Options{PlainAddr: busy.Addr().String()}); err == nil {
		t.Fatal("served on a plain address in use")
	}
	dir := t.TempDir()
	writePair(t, dir, 12)
	src, _ := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	if err := Serve(context.Background(), http.NotFoundHandler(), Options{Source: src, PlainListener: pl, TLSAddr: busy.Addr().String()}); err == nil {
		t.Fatal("served on a TLS address in use")
	}
	// The plain listener is closed again, so its port is free.
	again, err := net.Listen("tcp", pl.Addr().String())
	if err != nil {
		t.Fatalf("the plain listener was left open: %v", err)
	}
	again.Close()
}

func TestARequestPastTheLingerIsCutAndSaid(t *testing.T) {
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	logged := &lockedBuffer{}
	entered, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, h, Options{PlainListener: pl, ShutdownDelay: -1, Linger: time.Millisecond,
			Log: slog.New(slog.NewTextHandler(logged, nil))})
	}()
	go func() {
		res, err := http.Get("http://" + pl.Addr().String() + "/slow")
		if err == nil {
			res.Body.Close()
		}
	}()
	<-entered
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	close(release)
	if !strings.Contains(logged.String(), "were cut") {
		t.Fatalf("log %q", logged.String())
	}
}

func TestFileSourceRefusesMissingFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")); err == nil {
		t.Fatal("a missing pair loaded")
	}
	if _, err := (&Files{}).GetCertificate(nil); err == nil || !strings.Contains(err.Error(), "no certificate loaded") {
		t.Fatalf("an empty source: %v", err)
	}
}

func TestRunSaysOnceThatTheFilesDoNotLoadAndRecovers(t *testing.T) {
	dir := t.TempDir()
	writePair(t, dir, 21)
	src, err := FileSource(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	logged := &lockedBuffer{}
	src.Log = slog.New(slog.NewTextHandler(logged, nil))
	src.Every = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { src.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	if err := os.Remove(filepath.Join(dir, "tls.key")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the warning", func() bool { return strings.Contains(logged.String(), "do not load") })
	writePair(t, dir, 22)
	waitFor(t, "the new pair", func() bool {
		c, _ := src.GetCertificate(nil)
		return c.Leaf.SerialNumber.Int64() == 22
	})
	if n := strings.Count(logged.String(), "do not load"); n != 1 {
		t.Fatalf("warned %d times", n)
	}
}
