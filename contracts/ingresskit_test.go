package contracts

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The ingress calls as plain requests: what auth's Normalizer and SessionGate
// ask qits-idp. auth's own probes are tested in auth.
var fakeIngressCalls = func() IdpCalls {
	c := fakeIdpCalls
	post := func(ctx context.Context, client *http.Client, url, auth, ctype, body string) error {
		req, _ := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", ctype)
		return send(client, req, 200)
	}
	c.Grant = func(ctx context.Context, client *http.Client, idp, authorization string) error {
		return post(ctx, client, idp+"/token", authorization, "application/x-www-form-urlencoded", "grant_type=client_credentials")
	}
	introspect := func(path string) func(context.Context, *http.Client, string, string, string, string) error {
		return func(ctx context.Context, client *http.Client, idp, id, secret, value string) error {
			req, _ := http.NewRequestWithContext(ctx, "POST", idp+path, strings.NewReader(`{"token":"`+value+`"}`))
			req.SetBasicAuth(id, secret)
			req.Header.Set("Content-Type", "application/json")
			return send(client, req, 200)
		}
	}
	c.IntrospectToken = introspect("/api/tokens/introspect")
	c.IntrospectSession = introspect("/api/sessions/introspect")
	return c
}()

func TestIdpPactHoldsTheIngressCalls(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
	t.Setenv(UpdateEnv, "true")
	IdpPact(t, idpMasters, fakeIngressCalls).Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-demo-service_qits-integrations-golib_qits-idp-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pact struct {
		Interactions []struct {
			Description    string
			ProviderState  string                  `json:"providerState"`
			ProviderStates []struct{ Name string } `json:"providerStates"`
			Response       struct{ Status int }
		}
	}
	if err := json.Unmarshal(raw, &pact); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, i := range pact.Interactions {
		got = append(got, i.Description)
	}
	sort.Strings(got)
	want := []string{
		"auth.ClientCredentials: issueToken",
		"auth.Normalizer: introspectToken (a deleted token)",
		"auth.Normalizer: introspectToken (a live token)",
		"auth.Normalizer: issueToken (a caller's client id and secret)",
		"auth.Normalizer: issueToken (a wrong secret)",
		"auth.SessionGate: introspectSession (a live session)",
		"auth.SessionGate: introspectSession (no session)",
		"auth.Validator: getJwks",
		"auth.Validator: getOpenIdConfiguration",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("interactions:\n%s", strings.Join(got, "\n"))
	}
}

func childIngressGuard(t *testing.T) {
	fakeRepo(t, map[string]string{
		ReleaseConfig: declaredRelease,
		"main.go":     "package main\n\nimport \"example.test/qits-integrations-golib/auth\"\n\nvar _ = auth.SessionGate{}\n\nfunc main() {}\n",
	})
	calls := fakeIdpCalls
	if os.Getenv("CHILD_PASS") != "" {
		calls = fakeIngressCalls
	}
	Guard(t, GuardOptions{Pacts: []ConsumerPact{IdpPact(t, idpMasters, calls)}})
}

func TestGuardWantsTheIngressRowsForTheIngressParts(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childIngressGuard(t)
		return
	}
	out, err := runChild(t, "TestGuardWantsTheIngressRowsForTheIngressParts")
	if want := "uses auth.SessionGate, which calls qits-idp-service introspectSession, and no pact holds that operation"; err == nil || !strings.Contains(out, want) {
		t.Errorf("the guard did not say %q:\n%s", want, out)
	}
	if out, err := runChild(t, "TestGuardWantsTheIngressRowsForTheIngressParts", "CHILD_PASS=1"); err != nil {
		t.Fatalf("the guard failed with the ingress rows:\n%s", out)
	}
}

var certificatesMasters = os.DirFS(must(filepath.Abs("testdata/golden-masters/qits-certificates")))

// fakeCertificatesCalls asks what tlscert and trust.Workload ask: GET with the
// bearer (and If-None-Match for the serial held) and POST with the JSON CSR.
var fakeCertificatesCalls = CertificatesCalls{
	Fetch: func(ctx context.Context, c *http.Client, url, authorization, serial string) error {
		req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		req.Header.Set("Authorization", authorization)
		want := 200
		if serial != "" {
			req.Header.Set("If-None-Match", `"`+serial+`"`)
			want = 304
		}
		return send(c, req, want)
	},
}

var fakeWorkloadCall = func(ctx context.Context, c *http.Client, url, csrPEM string) error {
	body, _ := json.Marshal(map[string]string{"csr": csrPEM})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer contract-workload-token")
	return send(c, req, http.StatusCreated)
}

func TestCertificatesPactHoldsTheFetch(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease + "    qits-certificates-service: { packages: [maven] }\n"})
	t.Setenv(UpdateEnv, "true")
	CertificatesPact(t, certificatesMasters, fakeCertificatesCalls).Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-demo-service_qits-integrations-golib_qits-certificates-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"tlscert.Holder: getPublicCertificate (the certificate)"`,
		`"tlscert.Holder: getPublicCertificate (the serial held)"`,
		`"tlscert.Holder: getPublicCertificate (none yet)"`,
		`"If-None-Match"`, `"status": 304`, `"status": 503`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the pact lacks %s", want)
		}
	}
}

func TestCertificatesPactHoldsWorkloadRowsWithoutAuthorizationHeader(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease + "    qits-certificates-service: { packages: [maven] }\n"})
	t.Setenv(UpdateEnv, "true")
	calls := fakeCertificatesCalls
	calls.IssueWorkload = fakeWorkloadCall
	CertificatesPact(t, certificatesMasters, calls).Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-demo-service_qits-integrations-golib_qits-certificates-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pact struct {
		Interactions []struct {
			Description string
			Request     struct {
				Headers map[string]any
			}
			Response struct {
				Status int
			}
		}
	}
	if err := json.Unmarshal(raw, &pact); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, i := range pact.Interactions {
		got = append(got, i.Description)
		if strings.HasPrefix(i.Description, "trust.Workload:") {
			for k := range i.Request.Headers {
				if strings.EqualFold(k, "Authorization") {
					t.Errorf("%s must not record an Authorization header, got %v", i.Description, i.Request.Headers)
				}
			}
		}
	}
	sort.Strings(got)
	want := []string{
		"tlscert.Holder: getPublicCertificate (none yet)",
		"tlscert.Holder: getPublicCertificate (the certificate)",
		"tlscert.Holder: getPublicCertificate (the serial held)",
		"trust.Workload: issueWorkloadCertificate (issued)",
		"trust.Workload: issueWorkloadCertificate (refused)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("interactions:\n%s", strings.Join(got, "\n"))
	}
}

func TestCertificatesPactHoldsWorkloadOnly(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease + "    qits-certificates-service: { packages: [maven] }\n"})
	t.Setenv(UpdateEnv, "true")
	CertificatesPact(t, certificatesMasters, CertificatesCalls{IssueWorkload: fakeWorkloadCall}).Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-demo-service_qits-integrations-golib_qits-certificates-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"trust.Workload: issueWorkloadCertificate (issued)"`,
		`"trust.Workload: issueWorkloadCertificate (refused)"`,
		`"status": 201`, `"status": 403`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the pact lacks %s", want)
		}
	}
	if strings.Contains(string(raw), "getPublicCertificate") {
		t.Errorf("workload-only pact unexpectedly contains getPublicCertificate")
	}
}

func childWorkloadGuard(t *testing.T) {
	fakeRepo(t, map[string]string{
		ReleaseConfig: declaredRelease + "    qits-certificates-service: { packages: [maven] }\n",
		"main.go":     "package main\n\nimport \"example.test/qits-integrations-golib/trust\"\n\nvar _ = trust.Workload{}\n\nfunc main() {}\n",
	})
	calls := fakeCertificatesCalls
	if os.Getenv("CHILD_PASS") != "" {
		calls.IssueWorkload = fakeWorkloadCall
	}
	Guard(t, GuardOptions{Pacts: []ConsumerPact{CertificatesPact(t, certificatesMasters, calls)}})
}

func TestGuardWantsTheWorkloadRowsForTrustWorkload(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childWorkloadGuard(t)
		return
	}
	out, err := runChild(t, "TestGuardWantsTheWorkloadRowsForTrustWorkload")
	if want := "uses trust.IssueWorkload, which calls qits-certificates-service issueWorkloadCertificate, and no pact holds that operation"; err == nil || !strings.Contains(out, want) {
		t.Errorf("the guard did not say %q:\n%s", want, out)
	}
	if out, err := runChild(t, "TestGuardWantsTheWorkloadRowsForTrustWorkload", "CHILD_PASS=1"); err != nil {
		t.Fatalf("the guard failed with the workload rows:\n%s", out)
	}
}
