package accesstoken_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/accesstoken"
)

func jwt(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func valid(t *testing.T, org string) string {
	return jwt(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "https://pinecone.io/orgId": org})
}

func file(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func source(t *testing.T, file, static, org string) *accesstoken.Source {
	t.Helper()
	t.Setenv(accesstoken.FileEnv, file)
	t.Setenv(accesstoken.StaticEnv, static)
	s, err := accesstoken.FromEnv(org)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTheFileIsReadForEveryCall(t *testing.T) {
	first, second := valid(t, "org-1"), valid(t, "org-1")+"x"
	p := file(t, first+"\n")
	s := source(t, p, "", "org-1")
	if got, err := s.Token(t.Context(), ""); err != nil || got != first {
		t.Fatalf("want the trimmed file, have %v", err)
	}
	if err := os.WriteFile(p, []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Token(t.Context(), ""); got != second {
		t.Error("a rewritten file must be read again")
	}
}

func TestStaticToken(t *testing.T) {
	tok := valid(t, "org-1")
	if got, err := source(t, "", tok, "").Token(t.Context(), "org-1"); err != nil || got != tok {
		t.Fatalf("want the static token, have %v", err)
	}
}

func TestRefusals(t *testing.T) {
	soon := jwt(t, map[string]any{"exp": time.Now().Add(30 * time.Second).Unix(), "https://pinecone.io/orgId": "org-1"})
	cases := map[string]struct {
		file, static, org, callOrg, want string
	}{
		"no source":                 {want: "no Pinecone access token: set " + accesstoken.FileEnv},
		"missing file":              {file: filepath.Join(t.TempDir(), "gone"), want: accesstoken.FileEnv + ":"},
		"expires within 60s":        {file: file(t, soon), want: accesstoken.FileEnv + ": the access token expired or expires within a minute; refresh it"},
		"static expiring":           {static: soon, want: accesstoken.StaticEnv + ": the access token expired"},
		"another organization":      {static: valid(t, "org-2"), org: "org-1", want: `organization "org-2", not organization_id "org-1"`},
		"another environment's org": {static: valid(t, "org-2"), callOrg: "org-1", want: `organization "org-2", not the environment's organization "org-1"`},
		"no org claim":              {static: jwt(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix()}), org: "org-1", want: `organization ""`},
		"no exp":                    {static: jwt(t, map[string]any{"https://pinecone.io/orgId": "org-1"}), want: "no exp claim"},
		"not a JWT":                 {file: file(t, "fake-tok-0001"), want: "not a JWT"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := source(t, c.file, c.static, c.org).Token(t.Context(), c.callOrg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, have %v", c.want, err)
			}
			for _, secret := range []string{c.static, "fake-tok-0001", soon} {
				if secret != "" && strings.Contains(err.Error(), secret) {
					t.Errorf("the error carries the token: %v", err)
				}
			}
		})
	}
}

func TestBothVariablesAreRefused(t *testing.T) {
	t.Setenv(accesstoken.FileEnv, "/tmp/token")
	t.Setenv(accesstoken.StaticEnv, "x")
	if _, err := accesstoken.FromEnv(""); err == nil {
		t.Fatal("want a refusal")
	}
}
