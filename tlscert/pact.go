package tlscert

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// PactFetch is Holder's call to API A1, one step, for a consumer's pact test:
// contracts.CertificatesPact runs it against a pact mock server through
// client. authorization is the bearer as sent ("Bearer <token>"); serial,
// when not empty, is sent as If-None-Match. It returns nil for a 200 that
// holds a serial, a chain or certificate, and a key, and for a 304 to a
// serial; any other answer is an error. Not for production use.
func PactFetch(ctx context.Context, client *http.Client, url, authorization, serial string) error {
	token, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok {
		return fmt.Errorf("tlscert: %q is no bearer", authorization)
	}
	status, a, err := fetchCall(ctx, client, url, staticToken(token), serial)
	switch {
	case err != nil:
		return err
	case status == http.StatusNotModified && serial != "":
		return nil
	case status != http.StatusOK:
		return fmt.Errorf("tlscert: the certificates API answered %d", status)
	case a.Serial == "" || a.Key == "" || (a.Chain == "" && a.Certificate == ""):
		return errors.New("tlscert: the answer lacks the serial, the certificate or the key")
	}
	return nil
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }
