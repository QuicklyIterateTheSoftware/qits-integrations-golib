package trust

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// WorkloadURL returns QITS_WORKLOAD_CERTIFICATE_URL, else the workload
// certificate API under QITS_DOMAIN, else "".
func WorkloadURL() string {
	if u := strings.TrimSpace(os.Getenv("QITS_WORKLOAD_CERTIFICATE_URL")); u != "" {
		return u
	}
	if d := strings.TrimSpace(os.Getenv("QITS_DOMAIN")); d != "" {
		return "https://certificates.qits." + d + "/certificates/api/workload-certificates"
	}
	return ""
}

// IssueWorkload makes an EC P-256 key, sends only its CSR to qits-certificates
// with the service's bearer, and returns the certificate and key. The CSR has
// an empty subject: the CA names the certificate from the bearer. It refuses
// a URL where BearerAllowed does not admit the bearer (allowedHosts adds
// origins), and a redirect to another host carries no bearer.
func IssueWorkload(ctx context.Context, client *http.Client, url string, tokens TokenSource, allowedHosts ...string) (tls.Certificate, error) {
	if url == "" {
		return tls.Certificate{}, errors.New("trust: no workload certificate URL")
	}
	if tokens == nil {
		return tls.Certificate{}, errors.New("trust: a workload certificate needs the service's bearer")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	csr := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	answer, err := issueWorkloadCall(ctx, client, url, string(csr), tokens, allowedHosts)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := strings.TrimSpace(answer.Certificate) + "\n"
	if strings.TrimSpace(answer.Chain) != "" && !strings.Contains(answer.Chain, strings.TrimSpace(answer.Certificate)) {
		certPEM += strings.TrimSpace(answer.Chain) + "\n"
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("trust: the certificate does not match the key: %w", err)
	}
	return cert, nil
}

type workloadAnswer struct {
	Certificate string `json:"certificate"`
	Chain       string `json:"chain"`
}

func issueWorkloadCall(ctx context.Context, client *http.Client, url, csrPEM string, tokens TokenSource, allowedHosts []string) (workloadAnswer, error) {
	if url == "" {
		return workloadAnswer{}, errors.New("trust: no workload certificate URL")
	}
	if tokens == nil {
		return workloadAnswer{}, errors.New("trust: a workload certificate needs the service's bearer")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	c := *client
	own, keep := c.CheckRedirect, keepBearerOnRedirect("", allowedHosts)
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if own != nil {
			if err := own(req, via); err != nil {
				return err
			}
		}
		return keep(req, via)
	}
	client = &c

	body, _ := json.Marshal(map[string]string{"csr": csrPEM})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return workloadAnswer{}, fmt.Errorf("trust: the workload address %s is not usable", redactURL(url))
	}
	if !BearerAllowed(req.URL, "", allowedHosts) {
		return workloadAnswer{}, fmt.Errorf("trust: %s is not a platform host; the bearer is not sent there", req.URL.Redacted())
	}
	tok, err := tokens.Token(ctx)
	if err != nil {
		return workloadAnswer{}, fmt.Errorf("trust: no bearer: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := client.Do(req)
	if err != nil {
		return workloadAnswer{}, fmt.Errorf("trust: POST %s: %w", redactURL(url), err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		return workloadAnswer{}, fmt.Errorf("trust: POST %s answered %d", redactURL(url), res.StatusCode)
	}
	var answer workloadAnswer
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Certificate == "" {
		return workloadAnswer{}, fmt.Errorf("trust: the answer holds no certificate")
	}
	return answer, nil
}

// Workload keeps a workload certificate current. Its GetClientCertificate
// fits tls.Config, so a client presents the newest certificate.
type Workload struct {
	URL    string
	Tokens TokenSource
	Client *http.Client
	// AllowedHosts are further origins that may get the bearer (BearerAllowed).
	AllowedHosts []string

	mu   sync.RWMutex
	cert *tls.Certificate
}

// Current returns the certificate held, or nil.
func (w *Workload) Current() *tls.Certificate {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cert
}

// GetClientCertificate is for tls.Config.GetClientCertificate. Without a
// certificate it presents none.
func (w *Workload) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	if c := w.Current(); c != nil {
		return c, nil
	}
	return &tls.Certificate{}, nil
}

// Renew issues a new certificate now.
func (w *Workload) Renew(ctx context.Context) error {
	cert, err := IssueWorkload(ctx, w.Client, w.URL, w.Tokens, w.AllowedHosts...)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.cert = &cert
	w.mu.Unlock()
	return nil
}

// Run renews at two thirds of each certificate's life until ctx ends. A
// failure is retried after 30 s, doubling to at most 10 min.
func (w *Workload) Run(ctx context.Context) {
	retry := 30 * time.Second
	for {
		wait := retry
		if err := w.Renew(ctx); err == nil {
			retry = 30 * time.Second
			wait = renewAfter(w.Current(), time.Now())
		} else {
			retry = min(retry*2, 10*time.Minute)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func renewAfter(c *tls.Certificate, now time.Time) time.Duration {
	if c == nil || c.Leaf == nil {
		return 30 * time.Second
	}
	life := c.Leaf.NotAfter.Sub(c.Leaf.NotBefore)
	at := c.Leaf.NotBefore.Add(life * 2 / 3)
	return max(at.Sub(now), 30*time.Second)
}
