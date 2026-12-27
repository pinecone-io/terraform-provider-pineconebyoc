package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/client"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/issuer"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/mock"
)

func newClient(m *mock.Server) *client.Client {
	jwt := m.AccessToken(mock.Org, time.Now().Add(time.Hour))
	return &client.Client{
		APIURL:         m.URL,
		AccessToken:    func(context.Context, string) (string, error) { return jwt, nil },
		GlobalEnv:      "prod",
		UserAgent:      "terraform-provider-pineconebyoc/test",
		Retries:        3,
		RetryBaseDelay: time.Millisecond,
	}
}

func request(t *testing.T, m *mock.Server, c *client.Client) client.CreateEnvironmentRequest {
	t.Helper()
	k := mock.NewCluster(m)
	t.Cleanup(k.Close)
	proof, err := issuer.Cluster{Host: k.URL, CAPEM: k.CAPEM(), Token: mock.ClusterCredential, Tries: 1}.Proof(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	n, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	m.ResetCalls()
	return client.CreateEnvironmentRequest{Cloud: "aws", Region: "us-east-1", GlobalEnv: "prod", Name: n.Name, Issuer: mock.Issuer, Proof: proof}
}

func count(m *mock.Server, route string) int {
	n := 0
	for _, c := range m.Calls() {
		if c.Route == route {
			n++
		}
	}
	return n
}

func TestErrorsKeepOnlyTheMessageOrTheServersReason(t *testing.T) {
	cases := map[string]string{
		`{"Forbidden":"OWNER_ROLE_NEEDED"}`: "HTTP 400: Forbidden: OWNER_ROLE_NEEDED",
		`{"message":"bad region"}`:          "HTTP 400: bad region",
		`{"request":"echoed"}`:              "HTTP 400",
	}
	for body, want := range cases {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(body))
			}))
			defer s.Close()
			c := &client.Client{APIURL: s.URL, AccessToken: func(context.Context, string) (string, error) { return "t", nil }}
			if err := c.DeleteEnvironment(t.Context(), mock.Org, "env-1"); err == nil || !strings.HasSuffix(err.Error(), want) {
				t.Fatalf("want %q, have %v", want, err)
			}
		})
	}
}

func TestOnlyACreateRetriesALostAnswer(t *testing.T) {
	m := mock.New()
	t.Cleanup(m.Close)
	c := newClient(m)
	in := request(t, m, c)
	m.LoseAnswer(mock.EnvCreate)
	env, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if err != nil {
		t.Fatal(err)
	}
	if n, live := count(m, mock.EnvCreate), m.Live()["environments"]; env.Name != in.Name || n != 2 || live != 1 {
		t.Errorf("made %q in %d calls, %d environments live", env.Name, n, live)
	}
	m.LoseAnswer(mock.NameCreate)
	if _, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1"); err == nil || count(m, mock.NameCreate) != 1 {
		t.Errorf("want one failed call, have %v after %d", err, count(m, mock.NameCreate))
	}
}

func TestServerErrorsAreRetried(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	m.FailTimes(mock.NameCreate, http.StatusBadGateway, 3)
	if _, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1"); err != nil {
		t.Fatalf("three 5xx then success should pass after three retries: %v", err)
	}
	if n := count(m, mock.NameCreate); n != 4 {
		t.Errorf("want 4 calls, have %d", n)
	}
}

func TestRetriesStopAtThree(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	m.Fail(mock.NameCreate, http.StatusInternalServerError)
	_, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1")
	if !client.IsServerError(err) {
		t.Fatalf("want a server error, have %v", err)
	}
	if n := count(m, mock.NameCreate); n != 4 {
		t.Errorf("want 1 call and 3 retries, have %d calls", n)
	}
}

func TestClientErrorsAreNotRetried(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	m.Fail(mock.EnvCreate, http.StatusForbidden)
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, client.CreateEnvironmentRequest{Cloud: "aws", Region: "us-east-1"}); err == nil {
		t.Fatal("want an error")
	}
	if n := count(m, mock.EnvCreate); n != 1 {
		t.Errorf("a 4xx is final, have %d calls", n)
	}
}

func TestEveryAttemptAsksForTheToken(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	var asked atomic.Int32
	jwt := m.AccessToken(mock.Org, time.Now().Add(time.Hour))
	c.AccessToken = func(context.Context, string) (string, error) {
		asked.Add(1)
		return jwt, nil
	}
	m.FailTimes(mock.NameCreate, http.StatusBadGateway, 2)
	if _, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if n := asked.Load(); n != 3 {
		t.Errorf("a retry must read the token again: asked %d times for 3 attempts", n)
	}
}

func TestATokenErrorStopsTheCall(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	c.AccessToken = func(context.Context, string) (string, error) { return "", errors.New("no token here") }
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, client.CreateEnvironmentRequest{Cloud: "aws", Region: "us-east-1"}); err == nil || !strings.Contains(err.Error(), "no token here") {
		t.Fatalf("want the token error, have %v", err)
	}
	if n := len(m.Calls()); n != 0 {
		t.Errorf("%d calls reached the mock without a token", n)
	}
}

func TestBootstrapRefusalsKeepTheServersReason(t *testing.T) {
	m := mock.New()
	defer m.Close()
	member := m.AccessToken(mock.Org, time.Now().Add(time.Hour))
	m.Demote(member)
	cases := map[string]string{
		"a member, not the owner": member,
		"another organization":    m.AccessToken("org-2", time.Now().Add(time.Hour)),
	}
	for name, jwt := range cases {
		t.Run(name, func(t *testing.T) {
			c := newClient(m)
			c.AccessToken = func(context.Context, string) (string, error) { return jwt, nil }
			_, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1")
			if want := "HTTP 403: Forbidden: OWNER_ROLE_NEEDED"; err == nil || !strings.HasSuffix(err.Error(), want) {
				t.Fatalf("want %q, have %v", want, err)
			}
		})
	}
}

func TestCreateRefusesATakenName(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	m.Take(in.Name)
	_, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if !client.IsConflict(err) || !strings.Contains(err.Error(), "already taken") {
		t.Fatalf("want a 409 naming the clash, have %v", err)
	}
}

func TestErrorsKeepOnlyTheServerMessage(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	m.Fail(mock.EnvCreate, http.StatusBadRequest)
	_, err := c.CreateEnvironment(t.Context(), mock.Org, client.CreateEnvironmentRequest{Cloud: "aws", Region: "us-east-1"})
	if err == nil || !strings.Contains(err.Error(), "injected fault") || strings.Contains(err.Error(), "request") {
		t.Fatalf("want the message field only, have %v", err)
	}
}

func TestEveryCallSendsTheUserAgent(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	if _, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, in); err != nil {
		t.Fatal(err)
	}
	for _, call := range m.Calls() {
		if call.UserAgent != "terraform-provider-pineconebyoc/test" {
			t.Errorf("%s sent User-Agent %q", call.Route, call.UserAgent)
		}
	}
}

func TestDomainTheControlPlaneDroppedIsRefused(t *testing.T) {
	m := mock.New()
	defer m.Close()
	m.DropDomain = true
	c := newClient(m)
	in := request(t, m, c)
	d := "example.com"
	in.Domain = &d
	_, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if err == nil || !strings.Contains(err.Error(), "recorded domain") {
		t.Fatalf("want a refusal, have %v", err)
	}
}

func TestDelegationFQDNHasNoTrailingDot(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	env, err := c.CreateEnvironment(t.Context(), mock.Org, request(t, m, c))
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.CreateDNSDelegation(t.Context(), mock.Org, env.ID, strings.TrimSuffix(env.Name, ".byoc"), []string{"ns-1.example"})
	if err != nil {
		t.Fatal(err)
	}
	if d.FQDN != env.Name+".pinecone.io" {
		t.Errorf("delegated %q, want %q", d.FQDN, env.Name+".pinecone.io")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer other.Close()
	elsewhere := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	c := &client.Client{APIURL: api.URL, AccessToken: func(context.Context, string) (string, error) { return "jwt", nil }, Retries: 3, RetryBaseDelay: time.Millisecond}
	_, err := c.CreateEnvironment(t.Context(), mock.Org, client.CreateEnvironmentRequest{Cloud: "aws", Region: "us-east-1"})
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTemporaryRedirect {
		t.Fatalf("want the 307 as an error, have %v", err)
	}
	if n := reached.Load(); n > 0 {
		t.Errorf("the redirect target got %d requests", n)
	}
}

func TestInterruptedRetryReportsTheInterruption(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	c.RetryBaseDelay = time.Hour
	m.Fail(mock.NameCreate, http.StatusInternalServerError)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := c.NewEnvironmentName(ctx, "aws", "us-east-1")
	if !errors.Is(err, context.DeadlineExceeded) || client.IsServerError(err) || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("want the deadline first and the last 5xx as context, have %v", err)
	}
}

func TestCreateRefusesAnotherName(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	m.Rename = "aws-us-east-1-ffff.byoc"
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, in); err == nil || !strings.Contains(err.Error(), "named the environment") {
		t.Fatalf("want a refusal, have %v", err)
	}
}

func TestANonProdNameCarriesItsGlobalEnv(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	c.GlobalEnv = "ci"
	n, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1")
	if err != nil || !strings.HasPrefix(n.Name, "ci-aws-") {
		t.Fatalf("want a ci- name, have %q, %v", n.Name, err)
	}
}

func TestANameIsDrawnOnlyForALowercaseRegion(t *testing.T) {
	m := mock.New()
	defer m.Close()
	_, err := newClient(m).NewEnvironmentName(t.Context(), "aws", "US-EAST-1")
	if err == nil || !strings.Contains(err.Error(), "BYOC location") || count(m, mock.NameCreate) != 1 {
		t.Fatalf("want one 400 naming the location, have %v after %d calls", err, count(m, mock.NameCreate))
	}
}

func TestCreateRefusesANameForAnotherRegion(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	in.Name = strings.Replace(in.Name, "us-east-1", "us-west-2", 1)
	_, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if err == nil || !strings.Contains(err.Error(), "not an environment name for aws us-east-1") {
		t.Fatalf("want a 400 naming the region, have %v", err)
	}
}

func TestARepeatedCreateAnswersTheEnvironmentItMade(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	first, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if err != nil || again.ID != first.ID {
		t.Fatalf("want %s again, have %+v, %v", first.ID, again, err)
	}
}

func TestACreateThatFailedAfterItsWriteIsRetried(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	m.FailAfterWrite(mock.EnvCreate, http.StatusInternalServerError)
	env, err := c.CreateEnvironment(t.Context(), mock.Org, in)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(m, mock.EnvCreate); n != 2 {
		t.Errorf("want 2 calls, have %d", n)
	}
	if again, err := c.CreateEnvironment(t.Context(), mock.Org, in); err != nil || again.ID != env.ID {
		t.Fatalf("the retry must have answered the environment the first call wrote, have %+v, %v", again, err)
	}
}

func TestARepeatWithAnotherDomainConflicts(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	d := "a.example.com"
	in.Domain = &d
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, in); err != nil {
		t.Fatal(err)
	}
	other := "b.example.com"
	in.Domain = &other
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, in); !client.IsConflict(err) || !strings.Contains(err.Error(), "another domain") {
		t.Fatalf("want a 409 naming the domain, have %v", err)
	}
}

func TestAnIssuerServingAnotherNameConflicts(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	in := request(t, m, c)
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, in); err != nil {
		t.Fatal(err)
	}
	n, err := c.NewEnvironmentName(t.Context(), "aws", "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	in.Name = n.Name
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, in); !client.IsConflict(err) || !strings.Contains(err.Error(), "already serves another environment") {
		t.Fatalf("want the server's 409, have %v", err)
	}
}

func TestInfraRoutesRefuseAnEnvironmentOutsideTheOrganization(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	if _, err := c.CreateEnvironment(t.Context(), mock.Org, request(t, m, c)); err != nil {
		t.Fatal(err)
	}
	_, err := c.CreateAMPAccess(t.Context(), mock.Org, "env-unknown", "arn:aws:iam::1:role/r")
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("want a 403 for an id outside the organization, have %v", err)
	}
}

func TestInfraRoutesOfADeletedEnvironmentAreRefused(t *testing.T) {
	m := mock.New()
	defer m.Close()
	c := newClient(m)
	env, err := c.CreateEnvironment(t.Context(), mock.Org, request(t, m, c))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteEnvironment(t.Context(), mock.Org, env.ID); err != nil {
		t.Fatal(err)
	}
	var apiErr *client.APIError
	if err := c.DeleteAMPAccess(t.Context(), mock.Org, env.ID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("want the 403 of an environment outside the organization, have %v", err)
	}
}
