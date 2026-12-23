package auth

// This file is the same in auth and cors (only the package line differs), as
// origin.go is.

import (
	"os"
	"strings"
	"testing"
)

func TestOriginRuleEdges(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://example.org":               false, // the apex: public address (ninth review)
		"https://node.example.org":          false,
		"https://x.node.example.org":        false,
		"https://qits.example.org.evil.tld": false,
		"https://qits.example.org":          true,
		"https://ci.qits.example.org":       true,
		"https://CI.Qits.Example.Org":       true,
		"https://public.qits.example.org":   false,
		"https://PUBLIC.qits.example.org":   false,
		"https://public.qits.example.org.":  false,
		"https://x.public.qits.example.org": false,
		"https://ci.example.org":            false,
		"https://a.b.qits.example.org":      false,
		"https://-ci.qits.example.org":      false,
		"https://ci_x.qits.example.org":     false,
		"https://ci.acme.example.org":       false,
		"null":                              false,
		"https://null":                      false,
		"https://..example.org":             false,
		"https://example.org:443":           false,
		"https://user@ci.example.org":       false,
		"https://ci.example.org/":           false,
		"https://ci.example.org?q":          false,
		"https://ci.example.org#f":          false,
		"http://ci.example.org":             false,
		"https:opaque.example.org":          false,
		"https://ci.example.org%zz":         false,
		"https://":                          false,
		"":                                  false,
		"https://exampleXorg.evil.test":     false,
		"https://ci.qits.example.org:":      false, // tenth review: an empty port
		"https://ci.qits.example.org#":      false, // and an empty fragment
		"https://ci.qits.example.org?":      false,
		"https://ci.qits.example.org\t":     false,
		"HTTPS://ci.qits.example.org":       true,
	} {
		if got := admitsOrigin(origin, " .Example.ORG. "); got != want {
			t.Errorf("admitsOrigin(%q) = %v, want %v", origin, got, want)
		}
	}
	t.Setenv("QITS_DOMAIN", "example.org")
	if !admitsOrigin("https://ci.qits.example.org", "") {
		t.Error("QITS_DOMAIN is not used when the domain is empty")
	}
	t.Setenv("QITS_DOMAIN", "")
	if admitsOrigin("https://ci.qits.example.org", "") {
		t.Error("an origin was admitted with no domain at all")
	}
}

func TestThePublicHostIsKnown(t *testing.T) {
	for host, want := range map[string]bool{
		"public.qits.example.org":    true,
		"PUBLIC.qits.example.org.":   true,
		"a.public.qits.example.org":  true,
		"public.qits.example.org.ev": false,
		"ci.qits.example.org":        false,
		"public.example.org":         true, // qits-5005
		"xpublic.qits.example.org":   false,
	} {
		if got := isPublicHost(host, "example.org"); got != want {
			t.Errorf("isPublicHost(%q) = %v, want %v", host, got, want)
		}
	}
	if isPublicHost("public.qits.", "") && isPublicHost("public.qits.example.org", " ") {
		t.Error("a public host without a domain")
	}
}

func TestLoopbackRuleEdges(t *testing.T) {
	for origin, want := range map[string]bool{
		"http://localhost":         true,
		"http://127.0.0.1":         true,
		"http://127.0.0.1:4200":    true,
		"http://localhost:65535":   true,
		"http://localhost:65536":   false,
		"http://localhost:":        false,
		"http://localhost:1234567": false,
		"http://localhost:42a0":    false,
		"http://localhostx":        false,
		"http://127.0.0.1.evil":    false,
		"https://localhost":        false,
		"http://[::1]:4200":        false,
	} {
		if got := isLoopback(origin); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", origin, got, want)
		}
	}
}

// TestAPublicHostIsNoOrigin: qits-5005.
func TestAPublicHostIsNoOrigin(t *testing.T) {
	publicHostCases(t, "origin", func(origin string) string {
		if admitsOrigin(origin, "example.org") {
			return "admitted"
		}
		return "refused"
	})
}

// publicHostCases runs check on every line of kind in the table that
// qits-integrations-quarkus-javalib tests too (testdata/public-hosts.tsv).
func publicHostCases(t *testing.T, kind string, check func(input string) string) {
	t.Helper()
	raw, err := os.ReadFile("../testdata/public-hosts.tsv")
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for line := range strings.Lines(string(raw)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		cells := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(cells) != 3 {
			t.Fatalf("%q does not have three cells", line)
		}
		if cells[0] != kind {
			continue
		}
		ran++
		if got := check(cells[1]); got != cells[2] {
			t.Errorf("%s %q: %s, want %s", kind, cells[1], got, cells[2])
		}
	}
	if ran == 0 {
		t.Fatalf("no line of kind %s", kind)
	}
}

func TestPublicHostTable(t *testing.T) {
	publicHostCases(t, "host", func(host string) string {
		if isPublicHost(host, "example.org") {
			return "public"
		}
		return "other"
	})
	t.Setenv("QITS_DOMAIN", " Example.org. ")
	if !isPublicHost("acme.public.example.org", "") {
		t.Error("QITS_DOMAIN is not used when the domain is empty")
	}
}
