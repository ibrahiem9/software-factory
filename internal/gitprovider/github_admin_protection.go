package gitprovider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	strictjson "sigs.k8s.io/json"
)

// AdminProtection is the classic branch-protection setting that requires
// administrators to follow protected-branch rules. It does not describe
// rulesets, bypass allowances or whether the branch is protected at all.
type AdminProtection struct {
	Repository string `json:"repository"`
	BaseRef    string `json:"base_ref"`
	Enabled    bool   `json:"enabled"`
}

// AdminProtectionReader reads the classic enforce-admins setting for a branch.
type AdminProtectionReader interface {
	ReadAdminProtection(context.Context, string, string) (AdminProtection, error)
}

var _ AdminProtectionReader = (*GitHubClient)(nil)

// ReadAdminProtection reads only the classic enforce-admins setting. A 404 is
// represented as disabled; it never proves that the branch lacks protection.
// A 200 response must explicitly carry a non-null boolean enabled field.
// Redirects are rejected so the configured API origin remains the credential
// and identity boundary.
func (g *GitHubClient) ReadAdminProtection(ctx context.Context, repository, ref string) (AdminProtection, error) {
	if !repositoryPath.MatchString(repository) || !validProtectionRef(ref) {
		return AdminProtection{}, fmt.Errorf("invalid admin protection identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return AdminProtection{}, fmt.Errorf("invalid admin protection identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/branches/%s/protection/enforce_admins", g.baseURL, repository, url.PathEscape(ref)), nil)
	if err != nil {
		return AdminProtection{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return AdminProtection{}, fmt.Errorf("read admin protection: %w", err)
	}
	defer resp.Body.Close()
	out := AdminProtection{Repository: repository, BaseRef: ref}
	if resp.StatusCode == http.StatusNotFound {
		return out, nil
	}
	if resp.StatusCode != http.StatusOK {
		return AdminProtection{}, fmt.Errorf("read admin protection: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return AdminProtection{}, fmt.Errorf("invalid admin protection body")
	}
	if hasNextCheckRunLink(resp.Header) {
		return AdminProtection{}, fmt.Errorf("incomplete admin protection")
	}
	var wire *struct {
		Enabled *bool `json:"enabled"`
	}
	strictErrors, err := strictjson.UnmarshalStrict(raw, &wire, strictjson.DisallowDuplicateFields)
	if err != nil || len(strictErrors) != 0 || wire == nil || wire.Enabled == nil {
		return AdminProtection{}, fmt.Errorf("invalid admin protection body")
	}
	out.Enabled = *wire.Enabled
	return out, nil
}
