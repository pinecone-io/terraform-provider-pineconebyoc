// Package client makes the Pinecone BYOC registration calls. Routes, request and response fields
// follow the API exactly.
package client

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const HostedDomain = "pinecone.io"

type Client struct {
	APIURL string
	// TailnetURL takes the calls instead of APIURL when set, with no token: the tailnet identifies the caller.
	TailnetURL string
	// AccessToken is asked before every call, retries included: a run outlives a token.
	AccessToken func(ctx context.Context, org string) (string, error)
	GlobalEnv   string
	GCPProject  string
	UserAgent   string
	HTTP        *http.Client

	// Every 5xx is retried three times, after 2, 4 and 8 seconds.
	Retries        int
	RetryBaseDelay time.Duration
}

type APIError struct {
	Status  int
	Route   string
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s: HTTP %d", e.Route, e.Status)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Route, e.Status, e.Message)
}

func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func IsConflict(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

func IsServerError(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status >= 500 && e.Status <= 599
}

// noAnswerError is a call that may have reached the server.
type noAnswerError struct {
	route string
	err   error
}

func (e *noAnswerError) Error() string { return e.route + ": " + e.err.Error() }
func (e *noAnswerError) Unwrap() error { return e.err }

func isNoAnswer(err error) bool {
	var e *noAnswerError
	return errors.As(err, &e)
}

func ignoreNotFound(err error) error {
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) Backoff(ctx context.Context, attempt int) error {
	t := time.NewTimer(c.RetryBaseDelay << attempt)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type auth func(*http.Request) error

func (c *Client) user(org string) auth {
	return func(r *http.Request) error {
		if c.TailnetURL != "" {
			return nil
		}
		if c.AccessToken == nil {
			return errors.New("no Pinecone access token source")
		}
		jwt, err := c.AccessToken(r.Context(), org)
		if err != nil {
			return err
		}
		r.Header.Set("Authorization", "Bearer "+jwt)
		return nil
	}
}

func (c *Client) baseURL() string { return cmp.Or(c.TailnetURL, c.APIURL) }

func (c *Client) bootstrapURL() string { return c.baseURL() + "/internal/cpgw/infra/bootstrap" }

func (c *Client) envURL(envID string) string {
	return c.baseURL() + "/internal/cpgw/infra/environments/" + url.PathEscape(envID)
}

func (c *Client) do(ctx context.Context, method, url string, a auth, in, out any) error {
	return c.doWhile(ctx, IsServerError, method, url, a, in, out)
}

func (c *Client) doWhile(ctx context.Context, retry func(error) bool, method, url string, a auth, in, out any) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = c.once(ctx, method, url, a, in, out)
		if !retry(err) || attempt >= c.Retries {
			return err
		}
		if werr := c.Backoff(ctx, attempt); werr != nil {
			return fmt.Errorf("%w, waiting to retry after %v", werr, err)
		}
	}
}

func (c *Client) once(ctx context.Context, method, url string, a auth, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if a != nil {
		if err := a(req); err != nil {
			return err
		}
	}
	hc := http.Client{Timeout: time.Minute}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	// Go forwards the request body to another host on a redirect. Pinecone's API never redirects.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	route := method + " " + strings.TrimPrefix(url, c.baseURL())
	resp, err := hc.Do(req)
	if err != nil {
		// The transport error can carry the URL but never a header, so it holds no credential.
		return &noAnswerError{route, err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return &noAnswerError{route, err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{Status: resp.StatusCode, Route: route, Message: errorMessage(raw)}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%s: invalid response", route)
		}
	}
	return nil
}

// errorMessage keeps only the server's message field: a raw body can echo the request.
func errorMessage(raw []byte) string {
	var v struct {
		Message string `json:"message"`
		Error   any    `json:"error"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	msg := v.Message
	if msg == "" {
		if s, ok := v.Error.(string); ok {
			msg = s
		} else if m, ok := v.Error.(map[string]any); ok {
			msg, _ = m["message"].(string)
		}
	}
	if msg == "" {
		msg = taggedError(raw)
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// apiErrorKinds are the error kinds that carry a text. Any other field could echo the request.
var apiErrorKinds = []string{
	"NotFound", "BadRequest", "Forbidden", "Unauthenticated", "Conflict", "UnprocessableEntity", "Internal",
	"ServiceUnavailable",
}

// taggedError reads an error such as {"Forbidden":"OWNER_ROLE_NEEDED"}.
func taggedError(raw []byte) string {
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil || len(v) != 1 {
		return ""
	}
	for kind, detail := range v {
		if s, ok := detail.(string); ok && slices.Contains(apiErrorKinds, kind) {
			return kind + ": " + s
		}
	}
	return ""
}

func missing(route string, fields map[string]string) error {
	for name, v := range fields {
		if v == "" {
			return fmt.Errorf("%s: invalid response: %s missing", route, name)
		}
	}
	return nil
}

type EnvironmentName struct {
	Name    string `json:"name"`
	OrgID   string `json:"org_id"`
	OrgName string `json:"org_name"`
}

// NewEnvironmentName draws a name no environment has. The server holds nothing for it: a create that
// finds it taken fails.
func (c *Client) NewEnvironmentName(ctx context.Context, cloud, region string) (EnvironmentName, error) {
	var n EnvironmentName
	in := map[string]string{"cloud": cloud, "region": region, "global_env": c.GlobalEnv}
	if err := c.do(ctx, http.MethodPost, c.bootstrapURL()+"/environment-names", c.user(""), in, &n); err != nil {
		return n, err
	}
	return n, missing("new environment name", map[string]string{"name": n.Name, "org_id": n.OrgID, "org_name": n.OrgName})
}

type CreateEnvironmentRequest struct {
	Cloud                   string  `json:"cloud"`
	Region                  string  `json:"region"`
	GlobalEnv               string  `json:"global_env"`
	IsPublicEndpointEnabled bool    `json:"is_public_endpoint_enabled"`
	Domain                  *string `json:"domain,omitempty"`
	Name                    string  `json:"name"`
	Issuer                  string  `json:"issuer"`
	// Proof is a token the cluster minted for Pinecone's audience: it shows the caller controls Issuer.
	Proof string `json:"proof"`
}

type Environment struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	OrgID   string  `json:"org_id"`
	OrgName string  `json:"org_name"`
	Domain  *string `json:"domain"`
}

// CreateEnvironment refuses a token of another organization than org's: the drawn name and the
// cloud resources named after it belong to org. A repeated create answers the environment it made, so it
// also retries a lost answer.
func (c *Client) CreateEnvironment(ctx context.Context, org string, in CreateEnvironmentRequest) (Environment, error) {
	var env Environment
	retry := func(err error) bool { return IsServerError(err) || isNoAnswer(err) }
	if err := c.doWhile(ctx, retry, http.MethodPost, c.bootstrapURL()+"/environments", c.user(org), in, &env); err != nil {
		return env, err
	}
	return env, created(in, env)
}

func created(in CreateEnvironmentRequest, env Environment) error {
	if err := missing("create environment", map[string]string{"id": env.ID, "name": env.Name, "org_id": env.OrgID, "org_name": env.OrgName}); err != nil {
		return err
	}
	if env.Name != in.Name {
		return fmt.Errorf("control plane named the environment %q, not %q", env.Name, in.Name)
	}
	// A control plane that drops the domain advertises index hosts under pinecone.io, which nothing serves.
	if in.Domain != nil && (env.Domain == nil || *env.Domain != *in.Domain) {
		got := "none"
		if env.Domain != nil {
			got = *env.Domain
		}
		return fmt.Errorf("control plane recorded domain %q, expected %q: point api_url at a control plane that records one", got, *in.Domain)
	}
	return nil
}

// DeleteEnvironment counts an absent environment as deleted: the control plane answers 200 for one.
func (c *Client) DeleteEnvironment(ctx context.Context, orgID, id string) error {
	return ignoreNotFound(c.do(ctx, http.MethodDelete, c.bootstrapURL()+"/environments/"+id, c.user(orgID), nil, nil))
}

type DNSDelegation struct {
	ChangeID string `json:"change_id"`
	Status   string `json:"status"`
	FQDN     string `json:"fqdn"`
}

type dnsDelegationRequest struct {
	Subdomain   string   `json:"subdomain"`
	Nameservers []string `json:"nameservers"`
}

// CreateDNSDelegation is an upsert: an update posts it again with the new name servers.
func (c *Client) CreateDNSDelegation(ctx context.Context, org, envID, subdomain string, nameservers []string) (DNSDelegation, error) {
	var d DNSDelegation
	if err := c.do(ctx, http.MethodPost, c.envURL(envID)+"/dns-delegation", c.user(org), dnsDelegationRequest{subdomain, nameservers}, &d); err != nil {
		return d, err
	}
	d.FQDN = strings.TrimSuffix(d.FQDN, ".")
	return d, missing("create dns delegation", map[string]string{"fqdn": d.FQDN})
}

func (c *Client) DeleteDNSDelegation(ctx context.Context, org, envID, subdomain string, nameservers []string) error {
	return ignoreNotFound(c.do(ctx, http.MethodPost, c.envURL(envID)+"/dns-delegation/delete", c.user(org), dnsDelegationRequest{subdomain, nameservers}, nil))
}

type AMPAccess struct {
	PineconeRoleARN        string `json:"pinecone_role_arn"`
	AMPRemoteWriteEndpoint string `json:"amp_remote_write_endpoint"`
	AMPRegion              string `json:"amp_region"`
}

// CreateAMPAccess is an upsert: an update posts it again with the new role.
func (c *Client) CreateAMPAccess(ctx context.Context, org, envID, workloadRoleARN string) (AMPAccess, error) {
	var a AMPAccess
	if err := c.do(ctx, http.MethodPost, c.envURL(envID)+"/amp-access", c.user(org), map[string]string{"workload_role_arn": workloadRoleARN}, &a); err != nil {
		return a, err
	}
	return a, missing("create amp access", map[string]string{"pinecone_role_arn": a.PineconeRoleARN, "amp_remote_write_endpoint": a.AMPRemoteWriteEndpoint, "amp_region": a.AMPRegion})
}

func (c *Client) DeleteAMPAccess(ctx context.Context, org, envID string) error {
	return ignoreNotFound(c.do(ctx, http.MethodPost, c.envURL(envID)+"/amp-access/delete", c.user(org), nil, nil))
}
