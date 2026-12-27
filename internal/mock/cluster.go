package mock

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
)

const (
	TokenRequest      = "k8s.tokenrequest"
	ProofAudience     = "cpgw-issuer-registration"
	ClusterCredential = "k8s-aws-v1.mock"
	Issuer            = "https://oidc.eks.us-east-1.amazonaws.com/id/MOCK"
)

type proof struct{ issuer, audience string }

// Cluster plays the customer's Kubernetes API. Its proofs land in s, so s's environment create can
// check them.
type Cluster struct {
	*httptest.Server
	s *Server
}

func NewCluster(s *Server) *Cluster {
	c := &Cluster{s: s}
	mux := http.NewServeMux()
	s.handle(mux, TokenRequest, "POST /api/v1/namespaces/{ns}/serviceaccounts/{sa}/token", c.credential, c.tokenRequest)
	c.Server = httptest.NewTLSServer(mux)
	s.Cluster = c
	return c
}

func (c *Cluster) CAPEM() string { return PEM(c.Certificate()) }

func PEM(cert *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

func (c *Cluster) Proofs() []string {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	var out []string
	for p := range c.s.proofs {
		out = append(out, p)
	}
	return out
}

func (c *Cluster) credential(r *http.Request) (string, int, map[string]any) {
	if tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); tok != ClusterCredential {
		return "", http.StatusUnauthorized, map[string]any{"kind": "Status", "message": "Unauthorized"}
	}
	return "", 0, nil
}

func (c *Cluster) tokenRequest(w http.ResponseWriter, _ *http.Request, _ string, body map[string]any) {
	spec, _ := body["spec"].(map[string]any)
	auds, _ := spec["audiences"].([]any)
	if len(auds) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"kind": "Status", "message": "one audience"})
		return
	}
	aud, _ := auds[0].(string)
	c.s.n++
	tok := fmt.Sprintf("prf-%d", c.s.n)
	c.s.proofs[tok] = proof{issuer: Issuer, audience: aud}
	writeJSON(w, http.StatusCreated, map[string]any{"status": map[string]any{"token": tok, "expirationTimestamp": "2099-01-01T00:00:00Z"}})
}
