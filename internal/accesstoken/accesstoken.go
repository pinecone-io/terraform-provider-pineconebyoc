// Package accesstoken never authenticates or refreshes a login: whoever writes the token file keeps it fresh.
package accesstoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	FileEnv = "PINECONE_ACCESS_TOKEN_FILE"
	// StaticEnv is undocumented: nothing refreshes it.
	StaticEnv = "PINECONE_ACCESS_TOKEN"

	expiryMargin = time.Minute
)

// Source reads the token again for every call, so a run longer than a token's life picks up the
// one written last.
type Source struct {
	file, static, orgID string
}

// FromEnv refuses both variables set: either one silently winning would hide which login a run uses.
func FromEnv(orgID string) (*Source, error) {
	s := &Source{file: os.Getenv(FileEnv), static: os.Getenv(StaticEnv), orgID: orgID}
	if s.file != "" && s.static != "" {
		return nil, fmt.Errorf("set %s or %s, not both", FileEnv, StaticEnv)
	}
	return s, nil
}

// Token takes the organization the call acts on, when known, so a wrong login fails before any call and
// can't drop another organization's environment from state.
func (s *Source) Token(_ context.Context, org string) (string, error) {
	jwt, from := s.static, StaticEnv
	if s.file != "" {
		b, err := os.ReadFile(s.file)
		if err != nil {
			return "", fmt.Errorf("%s: %w; point it at a file holding a fresh access token", FileEnv, err)
		}
		jwt, from = strings.TrimSpace(string(b)), FileEnv
	}
	if jwt == "" {
		return "", fmt.Errorf("no Pinecone access token: set %s", FileEnv)
	}
	c, err := parse(jwt)
	if err != nil {
		return "", fmt.Errorf("%s: %w", from, err)
	}
	if !time.Now().Add(expiryMargin).Before(time.Unix(c.Exp, 0)) {
		return "", fmt.Errorf("%s: the access token expired or expires within a minute; refresh it", from)
	}
	if s.orgID != "" && c.Org != s.orgID {
		return "", fmt.Errorf("%s: the access token belongs to organization %q, not organization_id %q", from, c.Org, s.orgID)
	}
	if org != "" && c.Org != org {
		return "", fmt.Errorf("%s: the access token belongs to organization %q, not the environment's organization %q", from, c.Org, org)
	}
	return jwt, nil
}

type claims struct {
	Exp int64 `json:"exp"`
	// The server reads the organization from this claim.
	Org string `json:"https://pinecone.io/orgId"`
}

// parse skips the signature: the server verifies it, this only refuses early.
func parse(jwt string) (claims, error) {
	var c claims
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return c, errors.New("not a JWT")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, errors.New("not a JWT")
	}
	if c.Exp == 0 {
		return c, errors.New("the access token has no exp claim")
	}
	return c, nil
}
