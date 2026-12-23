package trust

import (
	"context"
	"net/http"
	"testing"
)

type anyToken struct{}

func (anyToken) Token(context.Context) (string, error) { return "t", nil }

// A client's own redirect rule does not switch off the bearer rule: Go itself
// keeps Authorization on a redirect to a name below the first host.
func TestIssueWorkloadKeepsTheBearerFromAPublicHost(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.org")
	sent, ruled := map[string]string{}, 0
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { ruled++; return nil },
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			sent[r.URL.Host] = r.Header.Get("Authorization")
			res := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: http.NoBody, Request: r}
			if r.URL.Host == "example.org" {
				res.StatusCode = http.StatusTemporaryRedirect
				res.Header.Set("Location", "https://acme.public.example.org/")
			}
			return res, nil
		}),
	}
	if _, err := IssueWorkload(context.Background(), client, "https://example.org/x", anyToken{}, "example.org"); err == nil {
		t.Fatal("a 403 was accepted")
	}
	if bearer, asked := sent["acme.public.example.org"]; !asked || bearer != "" || sent["example.org"] != "Bearer t" || ruled != 1 {
		t.Fatalf("sent %v, own rule asked %d times", sent, ruled)
	}
	if _, err := IssueWorkload(context.Background(), client, "https://acme.public.example.org/x", anyToken{}, "acme.public.example.org"); err == nil || len(sent) != 2 {
		t.Fatalf("a listed public host: err %v", err)
	}
}
