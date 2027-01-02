package gitprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	strictjson "sigs.k8s.io/json"
)

// ForcePushProtection is the classic allow-force-pushes configuration observed
// for one repository branch. A nil Enabled means the provider did not establish
// the setting; it does not mean force pushes are prohibited. It does not
// describe rulesets or other protection policy.
type ForcePushProtection struct {
	Repository string `json:"repository"`
	BaseRef    string `json:"base_ref"`
	Enabled    *bool  `json:"enabled"`
}

// ForcePushProtectionReader reads the classic allow-force-pushes setting for a
// branch.
type ForcePushProtectionReader interface {
	ReadForcePushProtection(context.Context, string, string) (ForcePushProtection, error)
}

var _ ForcePushProtectionReader = (*GitHubClient)(nil)

// ReadForcePushProtection reads only the classic allow_force_pushes setting. A
// 404 is represented with an unknown setting; it never proves that the branch
// lacks protection. A missing or null allow_force_pushes object also remains
// unknown. A present object must explicitly carry a non-null boolean enabled
// field. Duplicate fields are rejected throughout the document, including
// provider metadata that is deliberately excluded from the sanitized result.
// Redirects are rejected so the configured API origin remains the credential
// and identity boundary.
func (g *GitHubClient) ReadForcePushProtection(ctx context.Context, repository, ref string) (ForcePushProtection, error) {
	if !repositoryPath.MatchString(repository) || !validProtectionRef(ref) {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return ForcePushProtection{}, fmt.Errorf("invalid force push protection identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/branches/%s/protection", g.baseURL, repository, url.PathEscape(ref)), nil)
	if err != nil {
		return ForcePushProtection{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return ForcePushProtection{}, fmt.Errorf("read force push protection: %w", err)
	}
	defer resp.Body.Close()
	out := ForcePushProtection{Repository: repository, BaseRef: ref}
	if resp.StatusCode == http.StatusNotFound {
		return out, nil
	}
	if resp.StatusCode != http.StatusOK {
		return ForcePushProtection{}, fmt.Errorf("read force push protection: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	if hasNextCheckRunLink(resp.Header) {
		return ForcePushProtection{}, fmt.Errorf("incomplete force push protection")
	}
	// Validate duplicate keys throughout the document, including metadata and
	// nested protection objects that are deliberately excluded from the result.
	var document any
	strictErrors, err := strictjson.UnmarshalStrict(raw, &document, strictjson.DisallowDuplicateFields)
	if err != nil || len(strictErrors) != 0 {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	if _, ok := document.(map[string]any); !ok {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	var wire struct {
		AllowForcePushes json.RawMessage `json:"allow_force_pushes"`
	}
	strictErrors, err = strictjson.UnmarshalStrict(raw, &wire, strictjson.DisallowDuplicateFields)
	if err != nil || len(strictErrors) != 0 {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	value := bytes.TrimSpace(wire.AllowForcePushes)
	if len(value) == 0 || bytes.Equal(value, []byte("null")) {
		return out, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(value, &fields); err != nil || fields == nil {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	enabled, exists := fields["enabled"]
	if !exists {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	var flag *bool
	if err := json.Unmarshal(enabled, &flag); err != nil || flag == nil {
		return ForcePushProtection{}, fmt.Errorf("invalid force push protection body")
	}
	out.Enabled = flag
	return out, nil
}
