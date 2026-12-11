package contracts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/models"
)

func TestFormBodyGivesEachParamFieldAGenerator(t *testing.T) {
	op := Operation{Params: map[string]string{"token": "abc"}}
	got, ok := formBody(op, "application/x-www-form-urlencoded; charset=UTF-8",
		"grant_type=urn:x&subject_token={token}&scope=a%20b")
	if !ok {
		t.Fatal("a form with a {param} field was kept as text")
	}
	want := `{"grant_type":"urn:x",` +
		`"subject_token":{"pact:specification":"3.0.0","pact:matcher:type":"type","pact:generator:type":"ProviderState","expression":"${token}","value":"abc"},` +
		`"scope":"a b"}`
	if string(got) != want {
		t.Fatalf("form body =\n%s\nwant\n%s", got, want)
	}
}

func TestFormBodyKeepsOtherBodiesAsText(t *testing.T) {
	op := Operation{Params: map[string]string{"token": "abc"}}
	for name, c := range map[string]struct{ contentType, text string }{
		"a form with no param":  {"application/x-www-form-urlencoded", "grant_type=client_credentials"},
		"another media type":    {"text/plain", "subject_token={token}"},
		"a repeated form field": {"application/x-www-form-urlencoded", "a={token}&a=b"},
	} {
		if _, ok := formBody(op, c.contentType, c.text); ok {
			t.Errorf("%s: written as fields", name)
		}
	}
}

// The pact the FFI writes has the Java pact's shape: a provider-state generator
// at $.<field>, and the form text with the example in its place.
func TestAFormParamIsAProviderStateGeneratorInThePact(t *testing.T) {
	if os.Getenv("PACT_DO_NOT_TRACK") == "" {
		t.Setenv("PACT_DO_NOT_TRACK", "true")
	}
	g := MustReadGoldenMasters(t, idpMasters, "qits-idp-service")
	row, err := g.row(GoldenRow{State: "a service client calling its peers", OperationID: "issueToken",
		RequestHeaders: map[string]string{"Authorization": "{authorization}"}, Consumes: []string{"access_token"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	mock, err := consumer.NewV4Pact(consumer.MockHTTPProviderConfig{
		Consumer: "qits-form-consumer", Provider: "qits-idp-service",
		PactDir: dir, LogDir: filepath.Join(dir, "logs"),
	})
	if err != nil {
		t.Fatal(err)
	}
	given := mock.AddInteraction().GivenWithParameter(models.ProviderState{Name: row.State, Parameters: row.Params})
	err = row.Exchange(given.UponReceiving("form")).ExecuteTest(t, func(c consumer.MockServerConfig) error {
		form := url.Values{"grant_type": {"client_credentials"}, "audience": {fmt.Sprint(row.Params["audience"])}}
		req, _ := http.NewRequest("POST", fmt.Sprintf("http://%s:%d/idp/token", c.Host, c.Port), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", fmt.Sprint(row.Params["authorization"]))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("status %d", res.StatusCode)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "qits-form-consumer-qits-idp-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pact struct {
		Interactions []struct {
			Request struct {
				Body       struct{ Content string }
				Generators struct {
					Body map[string]struct{ Type, Expression string }
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &pact); err != nil {
		t.Fatal(err)
	}
	req := pact.Interactions[0].Request
	gen := req.Generators.Body["$.audience"]
	if gen.Type != "ProviderState" || gen.Expression != "${audience}" {
		t.Fatalf("body generators = %+v", req.Generators.Body)
	}
	sent, err := url.ParseQuery(req.Body.Content)
	if err != nil || sent.Get("grant_type") != "client_credentials" || sent.Get("audience") != fmt.Sprint(row.Params["audience"]) {
		t.Fatalf("form body = %q", req.Body.Content)
	}
}
