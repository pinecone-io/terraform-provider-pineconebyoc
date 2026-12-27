package issuer_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/issuer"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/mock"
)

func noWait(context.Context, int) error { return nil }

func fake(t *testing.T) (*mock.Server, *mock.Cluster) {
	t.Helper()
	m := mock.New()
	k := mock.NewCluster(m)
	t.Cleanup(func() { k.Close(); m.Close() })
	return m, k
}

func TestProofIsForTheDefaultServiceAccountAndPineconesAudience(t *testing.T) {
	m, k := fake(t)
	proof, err := issuer.Cluster{Host: k.URL, CAPEM: k.CAPEM(), Token: mock.ClusterCredential, Tries: 1}.Proof(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if proof == "" {
		t.Fatal("no proof")
	}
	c := m.Calls()[0]
	if c.Path != "/api/v1/namespaces/kube-system/serviceaccounts/default/token" {
		t.Errorf("asked %s", c.Path)
	}
	spec, _ := c.Body["spec"].(map[string]any)
	if auds, _ := spec["audiences"].([]any); len(auds) != 1 || auds[0] != issuer.Audience {
		t.Errorf("audiences %v", spec["audiences"])
	}
}

func TestHostMayEndWithASlash(t *testing.T) {
	_, k := fake(t)
	if _, err := (issuer.Cluster{Host: k.URL + "/", CAPEM: k.CAPEM(), Token: mock.ClusterCredential, Tries: 1}).Proof(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRefusalsAreRetriedAndKeepTheTokenOut(t *testing.T) {
	m, k := fake(t)
	const token = "not-the-credential"
	_, err := issuer.Cluster{Host: k.URL, CAPEM: k.CAPEM(), Token: token, Tries: 3, Before: noWait}.Proof(t.Context())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), token) {
		t.Fatalf("want a 401 without the token, have %v", err)
	}
	if n := len(m.Calls()); n != 3 {
		t.Errorf("want 3 tries, have %d", n)
	}
}

func TestOnlyTheGivenCAIsTrusted(t *testing.T) {
	m, k := fake(t)
	_, err := issuer.Cluster{Host: k.URL, CAPEM: anotherCA(t), Token: mock.ClusterCredential, Tries: 1}.Proof(t.Context())
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("want a TLS refusal, have %v", err)
	}
	if n := len(m.Calls()); n != 0 {
		t.Errorf("%d requests reached a host with another CA", n)
	}
}

// anotherCA is needed because every httptest server shares one certificate.
func anotherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return mock.PEM(cert)
}

func TestRefusesCleartextAndEmptyCA(t *testing.T) {
	cases := map[string]issuer.Cluster{
		"http host": {Host: "http://127.0.0.1:1", CAPEM: "x", Tries: 1},
		"no PEM":    {Host: "https://127.0.0.1:1", CAPEM: "not pem", Tries: 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := c.Proof(t.Context()); err == nil {
				t.Fatal("want a refusal")
			}
		})
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer elsewhere.Close()
	k := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer k.Close()
	ca := mock.PEM(k.Certificate())
	if _, err := (issuer.Cluster{Host: k.URL, CAPEM: ca, Token: "t", Tries: 1}).Proof(t.Context()); err == nil {
		t.Fatal("want the redirect as an error")
	}
	if n := reached.Load(); n > 0 {
		t.Errorf("the redirect target got %d requests", n)
	}
}
