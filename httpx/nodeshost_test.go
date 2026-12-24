package httpx

import (
	"net/http"
	"testing"
)

// TestTransportAtTheNodesHost: the service's token goes to nodes.<domain> and to
// nothing below it (qits-5014), with NewClient's redirect rule and with a
// client that has the Transport alone.
func TestTransportAtTheNodesHost(t *testing.T) {
	const top, below = "https://nodes.example.org", "https://web1.nodes.example.org"
	for name, check := range map[string]func(*http.Request, []*http.Request) error{
		"NewClient's rule": keepBearerOnRedirect("example.org", nil), "Transport alone": nil,
	} {
		for _, own := range []string{"", "Bearer callers-own"} {
			rec := &recorder{redirect: map[string]string{
				top + "/a":   below + "/b",
				below + "/b": below + "/c",
				below + "/c": "https://public.web1.nodes.example.org/d",
			}}
			client := &http.Client{CheckRedirect: check, Transport: &Transport{Base: rec, Tokens: &fakeTokens{}, Domain: "example.org"}}
			req, _ := http.NewRequest(http.MethodGet, top+"/a", nil)
			if own != "" {
				req.Header.Set("Authorization", own)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if len(rec.seen) != 4 {
				t.Fatalf("requests: %v", rec.seen)
			}
			for u, sent := range rec.seen {
				if got, want := sent != "", u == top+"/a"; got != want {
					t.Errorf("%s, caller's header %q: %s got a token: %v, want %v", name, own, u, got, want)
				}
			}
		}
	}
}

// TestACallersHeaderStaysOnTheHost: a redirect within one host keeps the
// caller's own header.
func TestACallersHeaderStaysOnTheHost(t *testing.T) {
	rec := &recorder{redirect: map[string]string{"https://other.test/a": "https://other.test/b"}}
	client := &http.Client{Transport: &Transport{Base: rec, Domain: "example.org"}}
	req, _ := http.NewRequest(http.MethodGet, "https://other.test/a", nil)
	req.Header.Set("Authorization", "Bearer callers-own")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if rec.seen["https://other.test/b"] != "Bearer callers-own" {
		t.Errorf("requests: %v", rec.seen)
	}
}
