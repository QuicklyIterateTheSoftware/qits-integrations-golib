package publicclaim

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// The wire as Go speaks it, pinned in testdata/wire. The Java client
// (qits-integrations-quarkus-javalib, qits-public-core) reads and writes the
// same bytes from a copy of these files. Rewrite them with
// QITS_GOLDEN_UPDATE=true; a change here is a protocol change.

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "wire", name)
	if os.Getenv("QITS_GOLDEN_UPDATE") == "true" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (write it with QITS_GOLDEN_UPDATE=true)", err)
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("%s changed:\nwant %x\n got %x", name, want, got)
	}
}

// The control stream's lines, one per message kind, as each side writes them.
func TestTheControlLinesArePinned(t *testing.T) {
	var out []byte
	for _, m := range []Message{
		{Op: "claim", Prefixes: []string{"/onboarding/api/redeem", "/onboarding/hooks"}, Service: "qits-onboarding-service", Version: "2026.1208.120000", Instance: "a1b2c3d4e5f6"},
		{Op: "claimed", Prefixes: []string{"/onboarding/api/redeem", "/onboarding/hooks"}, Task: "public-task-1"},
		{Op: "refused", Reason: NotDeclared, Prefix: "/githost/api"},
		{Op: "refused", Reason: Draining},
		{Op: "goaway"},
		{Op: "revoked", Prefix: "/onboarding/hooks"},
		{Op: "release"},
	} {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out = append(append(out, b...), '\n')
	}
	golden(t, "control.jsonl", out)
}

// recorder keeps what one side wrote.
type recorder struct {
	net.Conn
	mu  sync.Mutex
	out bytes.Buffer
}

func (r *recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.out.Write(p)
	r.mu.Unlock()
	return r.Conn.Write(p)
}

func (r *recorder) bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Clone(r.out.Bytes())
}

func quiet() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false
	return cfg
}

// One session in a fixed order: the service (yamux client) opens the control
// stream and writes its claim; qits-public (yamux server) answers, opens a
// request stream; the service accepts it; qits-public writes the request and
// closes; the service answers and closes; qits-public pings, then goes away. client.bin and
// server.bin are what each side wrote.
func TestTheSessionBytesArePinned(t *testing.T) {
	a, b := net.Pipe()
	cw, sw := &recorder{Conn: a}, &recorder{Conn: b}
	client, err := yamux.Client(cw, quiet())
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(sw, quiet())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	defer server.Close()
	claim := []byte(`{"op":"claim","prefixes":["/a"],"service":"svc","version":"1","instance":"h"}` + "\n")
	claimed := []byte(`{"op":"claimed","prefixes":["/a"],"task":"t"}` + "\n")
	request := []byte("GET /a HTTP/1.1\r\nHost: public.qits.example.test\r\n\r\n")
	response := []byte("HTTP/1.1 204 No Content\r\n\r\n")

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := server.Accept()
		if err != nil {
			t.Error(err)
		}
		accepted <- c
	}()
	ctl, err := client.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.Write(claim); err != nil {
		t.Fatal(err)
	}
	sctl := <-accepted
	readN(t, sctl, len(claim))
	if _, err := sctl.Write(claimed); err != nil {
		t.Fatal(err)
	}
	readN(t, ctl, len(claimed))

	go func() {
		c, err := client.Accept()
		if err != nil {
			t.Error(err)
		}
		accepted <- c
	}()
	req, err := server.Open()
	if err != nil {
		t.Fatal(err)
	}
	creq := <-accepted // the service accepts (ACK) before the request comes
	time.Sleep(20 * time.Millisecond)
	if _, err := req.Write(request); err != nil {
		t.Fatal(err)
	}
	if err := req.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(creq); !bytes.Equal(got, request) {
		t.Fatalf("request %q", got)
	}
	if _, err := creq.Write(response); err != nil {
		t.Fatal(err)
	}
	if err := creq.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(req); !bytes.Equal(got, response) {
		t.Fatalf("response %q", got)
	}
	if _, err := server.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := server.GoAway(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the send loop writes the go away
	golden(t, "client.bin", cw.bytes())
	golden(t, "server.bin", sw.bytes())
}

func readN(t *testing.T, c net.Conn, n int) {
	t.Helper()
	buf := make([]byte, n)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
}
