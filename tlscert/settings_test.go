package tlscert

import (
	"context"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

// A test points the holder at a fake through the settings, as the Java
// client's qits.certificates.client.url: no variable in the service.

func TestTheSettingsPointTheHolderAtTheAPI(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	f.set(issue(t, 0x61, time.Now().Add(60*24*time.Hour), "*.qits.example.test"))
	t.Setenv(EnvURL, f.srv.URL+"/certificates/api/public-certificate")
	t.Setenv(EnvAllowedHosts, " https://other.example.test , "+f.srv.URL)
	t.Setenv("QITS_TRUST_ANCHORS", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})))
	h, err := New(Options{Tokens: token{}, ServedHosts: []string{}, StartWithoutFiles: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Fetch(context.Background()); err != nil || h.Serial() != "61" {
		t.Fatalf("err %v serial %q", err, h.Serial())
	}
}

func TestTheURLSettingAloneSendsNoBearer(t *testing.T) {
	clearEnv(t)
	f := newFake(t)
	t.Setenv(EnvURL, f.srv.URL+"/certificates/api/public-certificate")
	minted := &countingTokens{}
	h, err := New(Options{Tokens: minted, ServedHosts: []string{}, StartWithoutFiles: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "not a platform host") {
		t.Fatalf("err = %v", err)
	}
	if minted.n != 0 || f.calls.Load() != 0 {
		t.Fatalf("a bearer was minted (%d) or sent (%d)", minted.n, f.calls.Load())
	}
}

func TestTheOptionsWinOverTheSettings(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvURL, "https://elsewhere.example.test/c")
	h, err := New(Options{URL: "https://x.qits.example.test/c", Tokens: token{}, ServedHosts: []string{}, StartWithoutFiles: true})
	if err != nil || h.url != "https://x.qits.example.test/c" {
		t.Fatalf("err %v url %s", err, h.url)
	}
	t.Setenv(EnvURL, "http://plain.example.test/c")
	if _, err := New(Options{Tokens: token{}, StartWithoutFiles: true}); err == nil {
		t.Fatal("a plain http setting was accepted")
	}
	t.Setenv(EnvURL, "")
	h, _ = New(Options{Tokens: token{}, StartWithoutFiles: true})
	if h.url != DefaultURL() {
		t.Fatalf("default %s", h.url)
	}
}

type countingTokens struct{ n int }

func (c *countingTokens) Token(context.Context) (string, error) { c.n++; return "t", nil }
