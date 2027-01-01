package cors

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

func TestPrivateSubdomainOriginRuleEdges(t *testing.T) {
	for origin, want := range map[string]bool{
		// Private sibling project origins (1 or 2 labels under <domain>)
		"https://acme.example.org":          true,
		"https://app.acme.example.org":      true,
		"https://App.Acme.Example.Org":      true,
		"HTTPS://app-1.acme-2.example.org":  true,
		"https://notpublic.example.org":     true,
		"https://public-x.example.org":      true,
		"https://xpublic.example.org":       true,
		"https://app.notpublic.example.org": true,
		"https://nodes-x.example.org":       true,
		"https://node-x.example.org":        true,
		"https://qits-x.example.org":        true,
		"https://qits.acme.example.org":     true,
		"https://node.acme.example.org":     true,
		"https://nodes.acme.example.org":    true,
		// Platform origins (handled by admitsOrigin, not admitsPrivateSubdomainOrigin)
		"https://qits.example.org":    false,
		"https://ci.qits.example.org": false,
		// Deeper than 2 labels under <domain>
		"https://a.b.acme.example.org": false,
		"https://a.b.qits.example.org": false,
		"https://a.b.c.example.org":    false,
		// Public hosts (never admitted)
		"https://public.example.org":        false,
		"https://PUBLIC.example.org":        false,
		"https://public.example.org.":       false,
		"https://acme.public.example.org":   false,
		"https://a.b.public.example.org":    false,
		"https://public.qits.example.org":   false,
		"https://x.public.qits.example.org": false,
		// Nodes / node subtrees (never admitted)
		"https://nodes.example.org":      false,
		"https://NODES.example.org":      false,
		"https://web1.nodes.example.org": false,
		"https://a.b.nodes.example.org":  false,
		"https://node.example.org":       false,
		"https://x.node.example.org":     false,
		// Apex, null, loopback, non-HTTPS, ports, trailing dots, malformed, foreign
		"https://example.org":               false,
		"https://acme.example.org.":         false,
		"https://app.acme.example.org.":     false,
		"https://acme.example.org:443":      false,
		"https://app.acme.example.org:8443": false,
		"https://app.acme.example.org:":     false,
		"http://acme.example.org":           false,
		"http://app.acme.example.org":       false,
		"http://localhost:4200":             false,
		"https://localhost":                 false,
		"null":                              false,
		"https://null":                      false,
		"":                                  false,
		"https://":                          false,
		"https://.example.org":              false,
		"https://..example.org":             false,
		"https://.acme.example.org":         false,
		"https://acme..example.org":         false,
		"https://-acme.example.org":         false,
		"https://acme-.example.org":         false,
		"https://-app.acme.example.org":     false,
		"https://app_.acme.example.org":     false,
		"https://acme.example.org/":         false,
		"https://acme.example.org?":         false,
		"https://acme.example.org#":         false,
		"https://user@acme.example.org":     false,
		"https://acme.example.org\t":        false,
		"https://acme.example.org%zz":       false,
		"https://acme.example.org.evil.tld": false,
		"https://evil.test":                 false,
		"https://evilexample.org":           false,
		"https://ｐublic.example.org":        false,
		"https://bücher.example.org":        false,
		"https://acme。example.org":          false,
	} {
		if got := admitsPrivateSubdomainOrigin(origin, " .Example.ORG. "); got != want {
			t.Errorf("admitsPrivateSubdomainOrigin(%q) = %v, want %v", origin, got, want)
		}
	}
	t.Setenv("QITS_DOMAIN", "example.org")
	if !admitsPrivateSubdomainOrigin("https://app.acme.example.org", "") {
		t.Error("QITS_DOMAIN is not used when the domain is empty")
	}
	t.Setenv("QITS_DOMAIN", "")
	if admitsPrivateSubdomainOrigin("https://app.acme.example.org", "") {
		t.Error("an origin was admitted with no domain at all")
	}
	// Every public host from the shared parity table must be refused.
	publicHostCases(t, "host", func(host string) string {
		if isPublicHost(host, "example.org") {
			if admitsPrivateSubdomainOrigin("https://"+host, "example.org") {
				return "admitted"
			}
			return "public"
		}
		return "other"
	})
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
