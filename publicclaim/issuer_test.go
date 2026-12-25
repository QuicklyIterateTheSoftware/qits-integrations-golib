package publicclaim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The public keys of seed 0x00..0x1f (the download-key test vector of
// qits-5197) and of the all-zero seed, as issuer-keys names them.
const (
	vectorPub = "A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg"
	zeroPub   = "O2onvM62pC1io6jQKm8Nc2UyFXcd4kOmOsBIoYtZ2ik"
)

func seedKey(seed func(i int) byte) ed25519.PublicKey {
	s := make([]byte, ed25519.SeedSize)
	for i := range s {
		s[i] = seed(i)
	}
	return ed25519.NewKeyFromSeed(s).Public().(ed25519.PublicKey)
}

func testKeys() []ed25519.PublicKey {
	return []ed25519.PublicKey{seedKey(func(i int) byte { return byte(i) }), seedKey(func(int) byte { return 0 })}
}

// keyID is the key id as text of 16 bytes n, n+1, ...
func keyID(n byte) string {
	b := make([]byte, 16)
	for i := range b {
		b[i] = n + byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// The issuer lines as the service writes them, byte for byte.
func TestTheIssuerLinesArePinned(t *testing.T) {
	for _, tc := range []struct {
		m    Message
		want string
	}{
		{Message{Op: "issuer-keys", Keys: []string{vectorPub, zeroPub}},
			`{"op":"issuer-keys","keys":["` + vectorPub + `","` + zeroPub + `"]}`},
		{Message{Op: "ended", Ended: []EndedID{{ID: "EBESExQVFhcYGRobHB0eHw", Until: 4102444800}, {ID: keyID(0), Until: 4102444801}}},
			`{"op":"ended","ended":[{"id":"EBESExQVFhcYGRobHB0eHw","until":4102444800},{"id":"AAECAwQFBgcICQoLDA0ODw","until":4102444801}]}`},
	} {
		raw, err := json.Marshal(tc.m)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != tc.want {
			t.Errorf("\n got %s\nwant %s", raw, tc.want)
		}
	}
	if keyID(0x10) != "EBESExQVFhcYGRobHB0eHw" {
		t.Fatal(keyID(0x10))
	}
}

// issuerLines is what the fake received from issuers after the claim, per
// session: every line but claim and release.
func issuerLines(f *fakePublic) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, l := range f.lines {
		if !strings.Contains(l, `{"op":"claim"`) && !strings.Contains(l, `{"op":"release"`) {
			out = append(out, l)
		}
	}
	return out
}

func serveIssuer(t *testing.T, p *pki, f *fakePublic, ingress bool, iss *Issuer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	opts := Options{Prefixes: []string{"/svc/api/public"}, Handler: answer("svc", 0),
		Workload: workload{p.leaf(t, nil, "application:svc")}, Roots: p.pool, Address: f.addr,
		ReleaseGrace: 10 * time.Millisecond, DrainTimeout: time.Second, Issuer: iss,
		Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	go func() {
		if ingress {
			opts.ServerName = ingressName
			c, err := newClaimerAt(publicIngress, opts)
			if err != nil {
				done <- err
				return
			}
			c.run(ctx)
			done <- nil
			return
		}
		opts.ServerName = publicName
		done <- Serve(ctx, opts)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the client did not end")
		}
	})
}

// On each session, after the claim: the whole ended backlog in lines of 256
// (until passed and malformed ids left out), issuer-keys last, then each key
// id ended as it ends. Both protocols alike.
func TestAnIssuerSendsTheBacklogThenItsKeysThenEachEnded(t *testing.T) {
	for _, ingress := range []bool{false, true} {
		t.Run(fmt.Sprint("ingress=", ingress), func(t *testing.T) {
			p := newPKI(t)
			var f *fakePublic
			if ingress {
				f = newFakeAt(t, p, "127.0.0.1", "0", IngressALPN, ingressName)
			} else {
				f = newFakePublic(t, p, "127.0.0.1", "0")
			}
			future := time.Unix(4102444800, 0)
			var backlog []Ended
			for n := range 300 {
				backlog = append(backlog, Ended{ID: keyID(byte(n)), Until: future.Add(time.Duration(n) * time.Second)})
			}
			// Left out: passed, and three ids that are not key ids.
			backlog = append(backlog, Ended{ID: keyID(7), Until: time.Now().Add(-time.Second)},
				Ended{ID: "short", Until: future}, Ended{ID: keyID(1)[:21] + "x", Until: future},
				Ended{ID: keyID(1) + "=", Until: future})
			calls := atomic.Int32{}
			iss := &Issuer{PublicKeys: testKeys(), Ended: func(context.Context) ([]Ended, error) {
				calls.Add(1)
				return backlog, nil
			}}
			serveIssuer(t, p, f, ingress, iss)
			eventually(t, "the backlog and the keys", func() bool { return len(issuerLines(f)) >= 3 })

			var first, rest []EndedID
			for n, e := range backlog[:300] {
				id := EndedID{ID: e.ID, Until: e.Until.Unix()}
				if n < 256 {
					first = append(first, id)
				} else {
					rest = append(rest, id)
				}
			}
			line := func(session int, m Message) string {
				raw, _ := json.Marshal(m)
				return fmt.Sprintf("%d %s", session, raw)
			}
			keys := `{"op":"issuer-keys","keys":["` + vectorPub + `","` + zeroPub + `"]}`
			want := []string{line(1, Message{Op: "ended", Ended: first}), line(1, Message{Op: "ended", Ended: rest}), "1 " + keys}
			if got := issuerLines(f); !equal(got, want) {
				t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}

			// A key ended now, with an until of fractional seconds rounded up;
			// one already passed is not sent.
			iss.End(keyID(0x10), time.Unix(4102444800, 1))
			iss.End(keyID(0x11), time.Now().Add(-time.Minute))
			want = append(want, `1 {"op":"ended","ended":[{"id":"EBESExQVFhcYGRobHB0eHw","until":4102444801}]}`)
			eventually(t, "the ended key", func() bool { return len(issuerLines(f)) >= 4 })
			time.Sleep(50 * time.Millisecond)
			if got := issuerLines(f); !equal(got, want) {
				t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}

			// A new session sends it all again, in the same order.
			f.goawayKeepGranting()
			eventually(t, "the second session's keys", func() bool { return len(issuerLines(f)) >= 7 })
			got := issuerLines(f)[4:7]
			if !strings.HasPrefix(got[0], `2 {"op":"ended"`) || !strings.HasPrefix(got[1], `2 {"op":"ended"`) || got[2] != "2 "+keys {
				t.Fatalf("second session:\n%s", strings.Join(got, "\n"))
			}
			if calls.Load() != 2 {
				t.Fatalf("Ended called %d times for two sessions", calls.Load())
			}
		})
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// While the backlog cannot be read, issuer-keys waits: an entry must know
// every ended key before a key of the issuer verifies. A key ended meanwhile
// is sent at once (the entry takes ended lines before issuer-keys too). With
// no backlog at all, issuer-keys is the only line.
func TestIssuerKeysWaitForTheBacklog(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	fail := atomic.Bool{}
	fail.Store(true)
	called := make(chan struct{}, 16)
	iss := &Issuer{PublicKeys: testKeys()[:1], Ended: func(context.Context) ([]Ended, error) {
		called <- struct{}{}
		if fail.Load() {
			return nil, errors.New("database down")
		}
		return nil, nil
	}}
	serveIssuer(t, p, f, false, iss)
	<-called
	iss.End(keyID(0x10), time.Unix(4102444800, 0))
	eventually(t, "the ended key", func() bool { return len(issuerLines(f)) == 1 })
	if got := issuerLines(f); got[0] != `1 {"op":"ended","ended":[{"id":"EBESExQVFhcYGRobHB0eHw","until":4102444800}]}` {
		t.Fatalf("%q", got)
	}
	fail.Store(false)
	eventually(t, "the keys", func() bool { return len(issuerLines(f)) == 2 })
	if got := issuerLines(f); got[1] != `1 {"op":"issuer-keys","keys":["`+vectorPub+`"]}` {
		t.Fatalf("%q", got)
	}
}

// A client without Issuer sends nothing new.
func TestNoIssuerNoIssuerLines(t *testing.T) {
	p := newPKI(t)
	f := newFakePublic(t, p, "127.0.0.1", "0")
	serveIssuer(t, p, f, false, nil)
	eventually(t, "the claim", func() bool { return f.live() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := issuerLines(f); len(got) != 0 {
		t.Fatalf("%q", got)
	}
}

func TestTheIssuerKeysAreChecked(t *testing.T) {
	five := append(append(testKeys(), testKeys()...), testKeys()[0])
	for name, keys := range map[string][]ed25519.PublicKey{
		"none":  nil,
		"five":  five,
		"short": {testKeys()[0][:31]},
	} {
		opts := Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{}, Address: "h.example.test:443",
			Issuer: &Issuer{PublicKeys: keys}}
		if _, err := newClaimer(opts); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	opts := Options{Prefixes: []string{"/a"}, Handler: answer("x", 0), Workload: workload{}, Address: "h.example.test:443",
		Issuer: &Issuer{PublicKeys: append(testKeys(), testKeys()...)}}
	if _, err := newClaimer(opts); err != nil {
		t.Errorf("four keys: %v", err)
	}
}

// More ended than one session holds while it is busy: the queue gives up
// and the session reads the whole backlog again instead of dropping one.
func TestAnOverfullQueueAsksForTheBacklog(t *testing.T) {
	iss := &Issuer{}
	q := iss.subscribe()
	for n := range maxPendingEnded + 1 {
		iss.End(keyID(byte(n)), time.Unix(4102444800, 0))
	}
	pending, overflow := q.take()
	if !overflow || len(pending) != 0 {
		t.Fatalf("%d pending, overflow %v", len(pending), overflow)
	}
	iss.End(keyID(1), time.Unix(4102444800, 0))
	if pending, overflow := q.take(); overflow || len(pending) != 1 {
		t.Fatalf("after: %d pending, overflow %v", len(pending), overflow)
	}
	iss.unsubscribe(q)
	iss.End(keyID(2), time.Unix(4102444800, 0))
	if pending, _ := q.take(); len(pending) != 0 {
		t.Fatal("an unsubscribed queue still gets keys")
	}
}
