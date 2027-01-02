package gitprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

// BranchProtection is the classic required-status-check configuration observed
// for one repository branch. It does not describe rulesets or bypass policy.
type BranchProtection struct {
	Repository string           `json:"repository"`
	BaseRef    string           `json:"base_ref"`
	Strict     bool             `json:"strict"`
	Checks     []ProtectedCheck `json:"checks"`
}

type ProtectedCheck struct {
	Name  string `json:"name"`
	AppID int64  `json:"app_id"`
}

type BranchProtectionReader interface {
	ReadBranchProtection(context.Context, string, string) (BranchProtection, error)
}

var _ BranchProtectionReader = (*GitHubClient)(nil)

// ReadBranchProtection reads only classic required checks. A 404 is represented
// as absent requirements; it never proves that the branch is protected.
func (g *GitHubClient) ReadBranchProtection(ctx context.Context, repository, ref string) (BranchProtection, error) {
	if !repositoryPath.MatchString(repository) || !validProtectionRef(ref) {
		return BranchProtection{}, fmt.Errorf("invalid branch protection identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return BranchProtection{}, fmt.Errorf("invalid branch protection identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/branches/%s/protection/required_status_checks", g.baseURL, repository, url.PathEscape(ref)), nil)
	if err != nil {
		return BranchProtection{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return BranchProtection{}, fmt.Errorf("read branch protection: %w", err)
	}
	defer resp.Body.Close()
	out := BranchProtection{Repository: repository, BaseRef: ref, Checks: []ProtectedCheck{}}
	if resp.StatusCode == http.StatusNotFound {
		return out, nil
	}
	if resp.StatusCode != http.StatusOK {
		return BranchProtection{}, fmt.Errorf("read branch protection: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return BranchProtection{}, fmt.Errorf("invalid branch protection body")
	}
	var wire struct {
		Strict *bool `json:"strict"`
		Checks *[]struct {
			Context string `json:"context"`
			AppID   *int64 `json:"app_id"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return BranchProtection{}, fmt.Errorf("decode branch protection: %w", err)
	}
	if wire.Strict == nil || wire.Checks == nil || len(*wire.Checks) > 1000 || hasNextCheckRunLink(resp.Header) {
		return BranchProtection{}, fmt.Errorf("incomplete branch protection")
	}
	out.Strict = *wire.Strict
	seen := make(map[string]bool, len(*wire.Checks))
	for _, check := range *wire.Checks {
		if check.Context == "" || strings.TrimSpace(check.Context) != check.Context || strings.ContainsFunc(check.Context, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) || seen[check.Context] {
			return BranchProtection{}, fmt.Errorf("incomplete or ambiguous branch protection")
		}
		seen[check.Context] = true
		appID := int64(0)
		if check.AppID != nil && *check.AppID > 0 {
			appID = *check.AppID
		}
		out.Checks = append(out.Checks, ProtectedCheck{Name: check.Context, AppID: appID})
	}
	return out, nil
}

func validProtectionRef(ref string) bool {
	if ref == "" || ref == "@" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " ~^:?*[\\\x7f") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.HasSuffix(ref, ".") || strings.ContainsFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
