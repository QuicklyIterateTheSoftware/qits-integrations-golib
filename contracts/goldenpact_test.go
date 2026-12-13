package contracts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestReadGoldenMastersNamesTheApplicationFromTheIndex(t *testing.T) {
	g := MustReadGoldenMasters(t, idpMasters, "qits-idp-service")
	if g.Repository != "qits-idp-service" || g.Application != "qits-idp" {
		t.Fatalf("golden masters = %s / %s", g.Repository, g.Application)
	}
	op, err := g.Operation("a service client calling its peers", "issueToken")
	if err != nil {
		t.Fatal(err)
	}
	if op.Method != "POST" || op.Path != "/idp/token" || op.Status != 200 || op.ContentType != "application/x-www-form-urlencoded" {
		t.Fatalf("operation = %+v", op)
	}
	if !g.Recorded("a published signing key", "getJwks") || g.Recorded("a published signing key", "issueToken") {
		t.Fatal("Recorded does not follow the index")
	}
}

func TestReadGoldenMastersRefusesWhatIsNoIndex(t *testing.T) {
	for name, files := range map[string]fstest.MapFS{
		"no index":       {},
		"another format": {"golden-masters/index.json": {Data: []byte(`{"formatVersion":2,"provider":"x"}`)}},
		"no provider":    {"golden-masters/index.json": {Data: []byte(`{"formatVersion":1}`)}},
	} {
		if _, err := ReadGoldenMasters(files, "qits-x-service"); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

func TestAMissingRecordingNamesTheStateItNeeds(t *testing.T) {
	g := MustReadGoldenMasters(t, idpMasters, "qits-idp-service")
	_, err := g.row(GoldenRow{State: "no such state", OperationID: "getJwks"})
	if err == nil || !strings.Contains(err.Error(), "needs provider state 'no such state' for getJwks in qits-idp-service") {
		t.Fatalf("err = %v", err)
	}
	_, err = g.row(GoldenRow{State: "a published signing key", OperationID: "issueToken"})
	if err == nil || !strings.Contains(err.Error(), "records the state without the operation") {
		t.Fatalf("err = %v", err)
	}
}

func TestARowReadsOnlyWhatTheRecordingHolds(t *testing.T) {
	g := MustReadGoldenMasters(t, idpMasters, "qits-idp-service")
	for name, r := range map[string]GoldenRow{
		"a path not recorded":    {Consumes: []string{"no_such_field"}},
		"exact, not consumed":    {Consumes: []string{"jwks_uri"}, Exact: []string{"issuer"}},
		"exact, the whole body":  {Consumes: []string{"$"}, Exact: []string{"$"}},
		"exact across an array":  {Consumes: []string{"grant_types_supported"}, Exact: []string{"grant_types_supported[]"}},
		"a header not recorded":  {ReadsHeaders: []string{"ETag"}},
		"exact names a non-leaf": {Consumes: []string{"$"}, Exact: []string{"claims_supported"}},
	} {
		r.State, r.OperationID = "a published signing key", "getOpenIdConfiguration"
		if _, err := g.row(r); err == nil {
			t.Errorf("%s: built", name)
		}
	}
}

// The matchers come from the index's frozen lists: ids a UUID regex, instants
// an ISO-8601 regex, other leaves by type, an array its recorded length.
func TestTheAnswerIsMatchedAsTheIndexFreezesIt(t *testing.T) {
	g := MustReadGoldenMasters(t, eventsMasters, "qits-events-service")
	op, err := g.Operation("an event with the given id", "getEvent")
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := g.Answer(op.State, op.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := responseBody(op, recorded, []string{"event.id", "event.occurredAt", "event.name"}, []string{"event.name"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	var event struct {
		Event map[string]any `json:"event"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatal(err)
	}
	rule := func(field string) any {
		m, _ := event.Event[field].(map[string]any)
		return m["regex"]
	}
	if rule("id") != uuidRegex || rule("occurredAt") != isoInstant || event.Event["name"] != "DeploymentActive" {
		t.Errorf("the answer is not matched as frozen:\n%s", got)
	}
	if strings.Contains(got, "payload") {
		t.Errorf("the answer binds a field nobody consumes:\n%s", got)
	}
}

func TestAnArrayIsItsRecordedLengthUnlessFilteredToTheState(t *testing.T) {
	g := MustReadGoldenMasters(t, idpMasters, "qits-idp-service")
	op, _ := g.Operation("a published signing key", "getOpenIdConfiguration")
	recorded, _ := g.Answer(op.State, op.OperationID)
	body, err := responseBody(op, recorded, []string{"grant_types_supported"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rule := body.(map[string]any)["grant_types_supported"].(map[string]any)
	if rule["min"] != 3 || rule["max"] != 3 {
		t.Fatalf("rule = %v", rule)
	}
	op, _ = g.Operation("a published signing key", "getJwks")
	recorded, _ = g.Answer(op.State, op.OperationID)
	body, err = responseBody(op, recorded, []string{"keys[].kid"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rule = body.(map[string]any)["keys"].(map[string]any)
	if _, ok := rule["max"]; ok || rule["min"] != 1 {
		t.Fatalf("a listFilteredTo array pins its length: %v", rule)
	}
}

func TestTheArrayElementsMustAgree(t *testing.T) {
	for name, list := range map[string]string{
		"a null":         `[{"a":1},null]`,
		"different keys": `[{"a":1},{"b":1}]`,
		"different kind": `[1,"x"]`,
	} {
		v, err := parseJSON([]byte(`{"l":` + list + `}`))
		if err != nil {
			t.Fatal(err)
		}
		op := Operation{State: "s", OperationID: "o", ids: map[string]bool{}, instants: map[string]bool{}, keys: map[string]bool{}}
		if _, err := responseBody(op, v, []string{"l"}, nil, nil); err == nil || !strings.Contains(err.Error(), "cannot express") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBasicCredential(t *testing.T) {
	id, secret, err := basicCredential("Basic dGVzdC1icm9hZDp0ZXN0LWJyb2FkLXNlY3JldA==")
	if err != nil || id != "test-broad" || secret != "test-broad-secret" {
		t.Fatalf("%s %s %v", id, secret, err)
	}
	if _, _, err := basicCredential("Bearer x"); err == nil {
		t.Fatal("a bearer read as Basic")
	}
}

// A binary request body holding NUL bytes (such as a PNG or GIF) is passed
// through pactffi_with_binary_body rather than pact-go's Body (which C.CString
// truncates at the first 0x00) or BinaryBody (which hardcodes
// application/octet-stream) and keeps the recording's Content-Type.
func TestGoldenRowBinaryBodyWithNulBytes(t *testing.T) {
	root := fakeRepo(t, nil)
	t.Setenv(UpdateEnv, "true")
	const pngB64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAwEwAB"
	idx := `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"no blob","params":{},"operations":[` +
		`{"operationId":"uploadBlob","method":"POST","path":"/demo/api/blobs","contentType":"image/png","bodyBase64":"` + pngB64 + `","status":201}` +
		`]}]}`
	g := MustReadGoldenMasters(t, masters(idx, nil), "qits-demo-service")
	p := g.Pact(t, "qits-a-service", nil, GoldenRow{
		Trigger: OnOperation("upload"), State: "no blob", OperationID: "uploadBlob",
		Call: func(ctx context.Context, base string, op Operation) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/demo/api/blobs", bytes.NewReader(op.BinaryBody))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", op.ContentType)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusCreated {
				return fmt.Errorf("status %d, want 201", res.StatusCode)
			}
			return nil
		},
	})
	p.Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-a-service_qits-demo-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.Contains(got, pngB64) || !strings.Contains(got, `"contentType": "image/png"`) || strings.Contains(got, "application/octet-stream") {
		t.Fatalf("pact missing binary body or wrong content-type:\n%s", got)
	}
}
