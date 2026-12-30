package trust

import (
	"context"
	"net/http"
)

// PactIssueWorkload is Workload's call to POST /certificates/api/workload-certificates,
// one step, for a consumer's pact test: contracts.CertificatesPact runs it against
// a pact mock server through client. It sends csrPEM with a dummy bearer (admitting
// the mock server's origin), returning nil on 200 or 201 with a non-empty certificate
// and an error otherwise, without pairing the certificate with a generated key.
// Not for production use.
func PactIssueWorkload(ctx context.Context, client *http.Client, url, csrPEM string) error {
	_, err := issueWorkloadCall(ctx, client, url, csrPEM, staticToken("contract-workload-token"), []string{url})
	return err
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }
