package httpx

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// send does one GET of raw with the caller's own Authorization, and returns
// the bearer each address saw.
func send(t *testing.T, client *http.Client, raw string, next map[string]string) (map[string]string, error) {
	t.Helper()
	seen := map[string]string{}
	base := roundTrip(func(r *http.Request) (*http.Response, error) {
		seen[r.URL.String()] = r.Header.Get("Authorization")
		res := &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: r}
		if to := next[r.URL.String()]; to != "" {
			res.StatusCode = http.StatusTemporaryRedirect
			res.Header.Set("Location", to)
		}
		return res, nil
	})
	client.Transport.(*Transport).Base = base
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer s3cret")
	res, err := client.Do(req)
	if err == nil {
		res.Body.Close()
	}
	return seen, err
}

// qits-5079: an Authorization the caller set itself goes to no public host,
// not on the first request either, and to every other host as before.
func TestTheCallersAuthorizationGoesToNoPublicHost(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	for name, client := range map[string]*http.Client{
		"NewClient(nil)": NewClient(nil),
		"with tokens":    NewClient(plainTokens{}),
	} {
		publicHostCases(t, "bearer", func(raw string) string {
			seen, err := send(t, client, raw, nil)
			if err == nil {
				for _, bearer := range seen {
					if bearer != "Bearer s3cret" {
						t.Errorf("%s: %s got %q", name, raw, bearer)
					}
				}
				return "sent"
			}
			if !errors.Is(err, errPublicHost) || strings.Contains(err.Error(), "s3cret") || len(seen) != 0 {
				t.Errorf("%s: %s: err %v, requests %d", name, raw, err, len(seen))
			}
			return "refused"
		})
	}
}

// Without an Authorization a public host is asked as before, and gets none of
// the service's own.
func TestAPublicHostIsStillAskedAnonymously(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	asked := 0
	client := NewClient(plainTokens{})
	client.Transport.(*Transport).Base = roundTrip(func(r *http.Request) (*http.Response, error) {
		asked++
		if r.Header.Get("Authorization") != "" {
			t.Errorf("%s got a bearer", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})
	res, err := client.Get("https://public.qits.example.org/onboarding")
	if err != nil || asked != 1 {
		t.Fatalf("err %v, asked %d", err, asked)
	}
	res.Body.Close()
}

// A redirect is followed without the header, not failed; also by a client
// that has only the Transport, on the second hop at the public host, where Go
// itself copies the header again.
func TestARedirectToAPublicHostIsFollowedWithoutTheCallersAuthorization(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	hops := map[string]string{
		"https://qits.example.org/":         "https://public.qits.example.org/1",
		"https://public.qits.example.org/1": "https://public.qits.example.org/2",
	}
	for name, client := range map[string]*http.Client{
		"NewClient":      NewClient(nil),
		"Transport only": {Transport: &Transport{}},
	} {
		seen, err := send(t, client, "https://qits.example.org/", hops)
		if err != nil || len(seen) != 3 || seen["https://qits.example.org/"] != "Bearer s3cret" {
			t.Fatalf("%s: err %v, seen %d", name, err, len(seen))
		}
		for raw, bearer := range seen {
			if u, _ := url.Parse(raw); u.Host != "qits.example.org" && bearer != "" {
				t.Errorf("%s: %s got the header", name, raw)
			}
		}
	}
}
