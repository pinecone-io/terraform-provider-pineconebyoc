// Package issuer asks the customer's Kubernetes API for the proof that registers its issuer with Pinecone.
package issuer

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	Audience = "cpgw-issuer-registration"
	// The default service account exists from cluster creation, before Helm installs anything.
	namespace, serviceAccount = "kube-system", "default"
	// The API server refuses a shorter expiry.
	lifetime = 10 * time.Minute
)

type Cluster struct {
	Host   string
	CAPEM  string
	Token  string
	Wrap   func(http.RoundTripper) http.RoundTripper
	Tries  int
	Before func(ctx context.Context, attempt int) error
}

func (c Cluster) Proof(ctx context.Context) (string, error) {
	hc, err := c.client()
	if err != nil {
		return "", err
	}
	route := fmt.Sprintf("TokenRequest %s/%s", namespace, serviceAccount)
	for attempt := 0; ; attempt++ {
		proof, retry, err := c.once(ctx, hc, route)
		if err == nil || !retry || attempt+1 >= c.Tries {
			return proof, err
		}
		if werr := c.Before(ctx, attempt); werr != nil {
			return "", fmt.Errorf("%w, waiting to retry after %v", werr, err)
		}
	}
}

func (c Cluster) client() (*http.Client, error) {
	u, err := url.Parse(c.Host)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("cluster host %q must be an https URL", c.Host)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(c.CAPEM)) {
		return nil, errors.New("cluster CA certificate holds no PEM certificate")
	}
	var rt http.RoundTripper = &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	if c.Wrap != nil {
		rt = c.Wrap(rt)
	}
	return &http.Client{
		Transport: rt,
		Timeout:   time.Minute,
		// Go forwards Authorization to another host on a redirect.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// once says whether a failure may pass: the service account and the caller's access entry appear
// some time after the cluster.
func (c Cluster) once(ctx context.Context, hc *http.Client, route string) (proof string, retry bool, err error) {
	body, _ := json.Marshal(map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "TokenRequest",
		"spec":       map[string]any{"audiences": []string{Audience}, "expirationSeconds": int(lifetime.Seconds())},
	})
	u := fmt.Sprintf("%s/api/v1/namespaces/%s/serviceaccounts/%s/token", strings.TrimRight(c.Host, "/"), namespace, serviceAccount)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := hc.Do(req)
	if err != nil {
		// The transport error can carry the URL but never a header.
		return "", true, fmt.Errorf("%s: %w", route, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", true, fmt.Errorf("%s: %w", route, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var st struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &st)
		retry := resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 || resp.StatusCode >= 500
		err := fmt.Errorf("%s: HTTP %d", route, resp.StatusCode)
		if st.Message != "" {
			err = fmt.Errorf("%w: %.200s", err, st.Message)
		}
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			err = fmt.Errorf("%w; the cluster token's identity must be a cluster admin", err)
		}
		return "", retry, err
	}
	var tr struct {
		Status struct {
			Token string `json:"token"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &tr) != nil || tr.Status.Token == "" {
		return "", false, fmt.Errorf("%s: invalid response", route)
	}
	return tr.Status.Token, false, nil
}
