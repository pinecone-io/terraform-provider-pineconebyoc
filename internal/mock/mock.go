// Package mock plays the Pinecone control plane in memory, for tests.
package mock

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	NameCreate = "name.create"
	EnvCreate  = "env.create"
	EnvDelete  = "env.delete"
	DNSCreate  = "dns.create"
	DNSDelete  = "dns.delete"
	DNSWait    = "dns.wait"
	AMPCreate  = "amp.create"
	AMPDelete  = "amp.delete"

	Org = "org-1"
)

type Call struct {
	Route     string
	Method    string
	Path      string
	UserAgent string
	Body      map[string]any
	Status    int
}

type fault struct {
	status     int
	afterWrite bool
	drop       bool
	// remaining is how many more calls fail. Negative fails until Clear.
	remaining int
}

type env struct {
	ID, Name, OrgID, OrgName, Issuer string
	Domain                           *string
}

type Server struct {
	*httptest.Server
	// DropDomain plays a control plane that does not record a customer domain.
	DropDomain bool
	Rename     string
	// Cluster is the last one NewCluster made, for configs that need its address.
	Cluster *Cluster

	mu      sync.Mutex
	held    bool
	n       int
	calls   []Call
	faults  map[string]*fault
	envs    map[string]*env
	users   map[string]string // access token -> organization
	members map[string]bool   // access tokens of users who aren't the organization's owner
	tailnet bool
	taken   map[string]bool // names an environment of another organization holds
	proofs  map[string]proof
	dns     map[string][]string
	amp     map[string]string // environment name -> workload role
}

func New() *Server {
	s := &Server{
		faults:  map[string]*fault{},
		envs:    map[string]*env{},
		users:   map[string]string{},
		members: map[string]bool{},
		taken:   map[string]bool{},
		proofs:  map[string]proof{},
		dns:     map[string][]string{},
		amp:     map[string]string{},
	}
	mux := http.NewServeMux()
	const boot, envInfra = "/internal/cpgw/infra/bootstrap", "/internal/cpgw/infra/environments/{env}"
	s.handle(mux, NameCreate, "POST "+boot+"/environment-names", s.user, s.nameCreate)
	s.handle(mux, EnvCreate, "POST "+boot+"/environments", s.user, s.envCreate)
	s.handle(mux, EnvDelete, "DELETE "+boot+"/environments/{id}", s.user, s.envDelete)
	s.handle(mux, DNSCreate, "POST "+envInfra+"/dns-delegation", s.owner, s.dnsCreate)
	s.handle(mux, DNSDelete, "POST "+envInfra+"/dns-delegation/delete", s.owner, s.dnsDelete)
	s.handle(mux, AMPCreate, "POST "+envInfra+"/amp-access", s.owner, s.ampCreate)
	s.handle(mux, AMPDelete, "POST "+envInfra+"/amp-access/delete", s.owner, s.ampDelete)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, Call{Route: "unknown", Method: r.Method, Path: r.URL.Path, Status: 404})
		w.WriteHeader(http.StatusNotFound)
	})
	s.Server = httptest.NewServer(mux)
	return s
}

// Fail makes every call to route answer status until Clear.
func (s *Server) Fail(route string, status int) { s.FailTimes(route, status, -1) }

// FailTimes makes the next n calls to route answer status.
func (s *Server) FailTimes(route string, status, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[route] = &fault{status: status, remaining: n}
}

// FailAfterWrite makes the next call to route act, then answer status.
func (s *Server) FailAfterWrite(route string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[route] = &fault{status: status, afterWrite: true, remaining: 1}
}

// LoseAnswer makes the next call to route act, then drops the connection.
func (s *Server) LoseAnswer(route string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[route] = &fault{afterWrite: true, drop: true, remaining: 1}
}

func (s *Server) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = map[string]*fault{}
}

func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Routes lists the routes that answered 2xx, in order.
func (s *Server) Routes() []string {
	var out []string
	for _, c := range s.Calls() {
		if c.Status >= 200 && c.Status < 300 {
			out = append(out, c.Route)
		}
	}
	return out
}

func (s *Server) ResetCalls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

// Live counts what exists server-side; all zero means nothing leaked.
func (s *Server) Live() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]int{
		"environments":    len(s.envs),
		"dns_delegations": len(s.dns),
		"amp_access":      len(s.amp),
	}
}

func (s *Server) Delegation(subdomain string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.dns[subdomain])
}

// WaitDelegated plays the parent zone: it serves the name servers the control plane holds now.
func (s *Server) WaitDelegated(ctx context.Context, fqdn string, nameServers []string) error {
	s.mu.Lock()
	got, held := slices.Clone(s.dns[strings.TrimSuffix(fqdn, ".byoc.pinecone.io")]), s.held
	served := !held && slices.Equal(got, nameServers)
	status := http.StatusOK
	if !served {
		status = http.StatusGatewayTimeout
	}
	s.calls = append(s.calls, Call{Route: DNSWait, Method: "DNS", Path: fqdn, Body: map[string]any{"nameservers": nameServers}, Status: status})
	s.mu.Unlock()
	switch {
	case held:
		<-ctx.Done()
		return fmt.Errorf("%s is not delegated: %w", fqdn, ctx.Err())
	case !served:
		return fmt.Errorf("%s is delegated to %v, not %v", fqdn, got, nameServers)
	}
	return nil
}

// HoldDelegations makes WaitDelegated wait out its deadline.
func (s *Server) HoldDelegations(hold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = hold
}

func (s *Server) AMPRole(envName string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.amp[envName]
}

func (s *Server) Environment(id string) (name string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.envs[id]
	if !ok {
		return "", false
	}
	return e.Name, true
}

type authFn func(r *http.Request) (principal string, status int, refusal map[string]any)

type handlerFn func(w http.ResponseWriter, r *http.Request, principal string, body map[string]any)

func (s *Server) handle(mux *http.ServeMux, route, pattern string, authn authFn, fn handlerFn) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.mu.Lock()
		defer s.mu.Unlock()
		rec := &recorder{ResponseWriter: w, status: 200}
		defer func() {
			s.calls = append(s.calls, Call{Route: route, Method: r.Method, Path: r.URL.Path, UserAgent: r.UserAgent(), Body: body, Status: rec.status})
		}()
		var principal string
		if authn != nil {
			p, status, refusal := authn(r)
			if status != 0 {
				writeJSON(rec, status, refusal)
				return
			}
			principal = p
		}
		if f, ok := s.faults[route]; ok && f.remaining != 0 {
			f.remaining--
			if f.afterWrite {
				fn(discard{}, r, principal, body)
			}
			if f.drop {
				rec.status = 0
				panic(http.ErrAbortHandler)
			}
			// Echoes the request to prove the client never surfaces anything but message.
			writeJSON(rec, f.status, map[string]any{"message": "injected fault", "request": string(raw)})
			return
		}
		fn(rec, r, principal, body)
	})
}

type discard struct{}

func (discard) Header() http.Header         { return http.Header{} }
func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) WriteHeader(int)             {}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
}

func (s *Server) AccessToken(org string, expiry time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	part := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	// jti keeps tokens apart without shifting the ids and names tests expect.
	jwt := part(map[string]any{"alg": "none"}) + "." + part(map[string]any{"exp": expiry.Unix(), "https://pinecone.io/orgId": org, "jti": len(s.users)}) + ".sig"
	s.users[jwt] = org
	return jwt
}

func (s *Server) Tailnet() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tailnet = true
}

func (s *Server) Demote(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.members[token] = true
}

// Remove deletes an environment out of band, as a destroy whose answer was lost does.
func (s *Server) Remove(envID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.envs, envID)
}

func (s *Server) Take(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taken[name] = true
}

// user refuses Api-Key, so a test fails if the client sends both.
func (s *Server) user(r *http.Request) (string, int, map[string]any) {
	if r.Header.Get("Api-Key") != "" {
		return "", http.StatusBadRequest, map[string]any{"InvalidArgument": "Api-Key sent with a user token"}
	}
	if s.tailnet {
		if r.Header.Get("Authorization") != "" {
			return "", http.StatusBadRequest, map[string]any{"InvalidArgument": "a token sent over the tailnet"}
		}
		return Org, 0, nil
	}
	jwt, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	org, known := s.users[jwt]
	if !ok || !known {
		return "", http.StatusUnauthorized, map[string]any{"Unauthenticated": "bad token"}
	}
	if org != Org || s.members[jwt] {
		return "", http.StatusForbidden, map[string]any{"Forbidden": "OWNER_ROLE_NEEDED"}
	}
	return org, 0, nil
}

// owner refuses an unknown or deleted environment like one of another organization.
func (s *Server) owner(r *http.Request) (string, int, map[string]any) {
	org, status, refusal := s.user(r)
	if status != 0 {
		return "", status, refusal
	}
	id := r.PathValue("env")
	e, ok := s.envs[id]
	if !ok || e.OrgID != org {
		return "", http.StatusForbidden, map[string]any{"Forbidden": "Environment '" + id + "' is not a BYOC environment of the organization"}
	}
	return e.Name, 0, nil
}

func (s *Server) next(prefix string) string {
	s.n++
	return fmt.Sprintf("%s-%d", prefix, s.n)
}

func (e *env) json(dropDomain bool) map[string]any {
	out := map[string]any{"id": e.ID, "name": e.Name, "org_id": e.OrgID, "org_name": e.OrgName}
	if e.Domain != nil && !dropDomain {
		out["domain"] = *e.Domain
	}
	return out
}

func str(body map[string]any, key string) string {
	v, _ := body[key].(string)
	return v
}

func (s *Server) nameCreate(w http.ResponseWriter, _ *http.Request, org string, body map[string]any) {
	cloud, region := str(body, "cloud"), str(body, "region")
	if !knownLocation(cloud, region) {
		serverError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cloud and region do not name a BYOC location")
		return
	}
	s.n++
	writeJSON(w, http.StatusOK, map[string]any{
		"name":     byocName(str(body, "global_env"), cloud, region, fmt.Sprintf("%04x", s.n)),
		"org_id":   org,
		"org_name": "Acme Corp",
	})
}

func byocName(globalEnv, cloud, region, suffix string) string {
	return prefix(globalEnv) + cloud + "-" + region + "-" + suffix + ".byoc"
}

func knownLocation(cloud, region string) bool {
	return slices.Contains([]string{"aws", "gcp", "azure"}, cloud) && region != "" &&
		!strings.HasPrefix(region, "-") && !strings.HasSuffix(region, "-") &&
		strings.Trim(region, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

func prefix(globalEnv string) string {
	if globalEnv == "prod" {
		return ""
	}
	return globalEnv + "-"
}

func serverError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}, "status": status})
}

func (s *Server) envCreate(w http.ResponseWriter, _ *http.Request, org string, body map[string]any) {
	cloud, region := str(body, "cloud"), str(body, "region")
	name, issuer, prf := str(body, "name"), str(body, "issuer"), str(body, "proof")
	p, minted := s.proofs[prf]
	switch {
	case !knownLocation(cloud, region):
		serverError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cloud and region do not name a BYOC location")
		return
	case name == "" || issuer == "" || prf == "":
		serverError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "name, issuer and proof are sent together")
		return
	case !strings.HasPrefix(issuer, "https://oidc.eks."):
		serverError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "issuer is not an EKS, GKE or AKS cluster OIDC issuer")
		return
	case !minted || p.issuer != issuer || p.audience != ProofAudience:
		serverError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "proof was refused")
		return
	case !s.nameFor(name, str(body, "global_env"), cloud, region):
		serverError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "name is not an environment name for "+cloud+" "+region)
		return
	}
	domain, _ := body["domain"].(string)
	if e := s.ofCluster(org, name, issuer); e != nil {
		if e.Domain == nil && domain != "" || e.Domain != nil && *e.Domain != domain {
			serverError(w, http.StatusConflict, "ALREADY_EXISTS", "environment "+name+" already exists for this cluster with another domain")
			return
		}
		writeJSON(w, http.StatusOK, e.json(s.DropDomain))
		return
	}
	switch {
	case s.bound(issuer):
		serverError(w, http.StatusConflict, "ALREADY_EXISTS", "issuer already serves another environment")
		return
	case s.taken[name] || s.named(name):
		serverError(w, http.StatusConflict, "ALREADY_EXISTS", "name "+name+" is already taken by another environment")
		return
	}
	s.n++
	e := &env{ID: fmt.Sprintf("env-%d", s.n), Name: cmp.Or(s.Rename, name), OrgID: org, OrgName: "Acme Corp", Issuer: issuer}
	if _, ok := body["domain"]; ok {
		e.Domain = &domain
	}
	s.envs[e.ID] = e
	writeJSON(w, http.StatusOK, e.json(s.DropDomain))
}

func (s *Server) ofCluster(org, name, issuer string) *env {
	for _, e := range s.envs {
		if e.OrgID == org && e.Name == name && e.Issuer == issuer {
			return e
		}
	}
	return nil
}

func (s *Server) bound(issuer string) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(s.envs)), func(e *env) bool { return e.Issuer == issuer })
}

func (s *Server) named(name string) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(s.envs)), func(e *env) bool { return e.Name == name })
}

func (s *Server) nameFor(name, globalEnv, cloud, region string) bool {
	head := byocName(globalEnv, cloud, region, "")
	suffix, ok := strings.CutPrefix(name, strings.TrimSuffix(head, ".byoc"))
	suffix, dot := strings.CutSuffix(suffix, ".byoc")
	return ok && dot && len(suffix) == 4 && strings.Trim(suffix, "0123456789abcdef") == ""
}

func (s *Server) envDelete(w http.ResponseWriter, r *http.Request, _ string, _ map[string]any) {
	if _, ok := s.envs[r.PathValue("id")]; !ok {
		notFound(w)
		return
	}
	delete(s.envs, r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{})
}

func nameservers(body map[string]any) []string {
	raw, _ := body["nameservers"].([]any)
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) dnsCreate(w http.ResponseWriter, _ *http.Request, _ string, body map[string]any) {
	sub := str(body, "subdomain")
	s.dns[sub] = nameservers(body)
	writeJSON(w, http.StatusOK, map[string]any{"change_id": s.next("change"), "status": "PENDING", "fqdn": sub + ".byoc.pinecone.io"})
}

func (s *Server) dnsDelete(w http.ResponseWriter, _ *http.Request, _ string, body map[string]any) {
	delete(s.dns, str(body, "subdomain"))
	writeJSON(w, http.StatusOK, map[string]any{"change_id": s.next("change"), "status": "PENDING"})
}

func (s *Server) ampCreate(w http.ResponseWriter, _ *http.Request, envName string, body map[string]any) {
	s.amp[envName] = str(body, "workload_role_arn")
	writeJSON(w, http.StatusOK, map[string]any{
		"pinecone_role_arn":         "arn:aws:iam::111122223333:role/amp-writer",
		"amp_remote_write_endpoint": "https://aps-workspaces.us-east-1.amazonaws.com/workspaces/ws-test/api/v1/remote_write",
		"amp_region":                "us-east-1",
	})
}

func (s *Server) ampDelete(w http.ResponseWriter, _ *http.Request, envName string, _ map[string]any) {
	delete(s.amp, envName)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}
