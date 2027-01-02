package gitprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	strictjson "sigs.k8s.io/json"
)

// ReviewBypassAllowances retains only actor counts, never provider identities.
// A nil observation means the provider did not establish the allowance lists.
type ReviewBypassAllowances struct {
	Users int `json:"users"`
	Teams int `json:"teams"`
	Apps  int `json:"apps"`
}

// ReviewProtection is the classic required-pull-request-review configuration
// observed for one repository branch. Bypass allowance counts cover classic
// review exemptions only, not rulesets or dismissal restrictions.
type ReviewProtection struct {
	Repository                   string                  `json:"repository"`
	BaseRef                      string                  `json:"base_ref"`
	RequiredApprovingReviewCount int                     `json:"required_approving_review_count"`
	DismissStaleReviews          bool                    `json:"dismiss_stale_reviews"`
	RequireLastPushApproval      bool                    `json:"require_last_push_approval"`
	RequireCodeOwnerReviews      bool                    `json:"require_code_owner_reviews"`
	BypassAllowances             *ReviewBypassAllowances `json:"bypass_allowances"`
}

type ReviewProtectionReader interface {
	ReadReviewProtection(context.Context, string, string) (ReviewProtection, error)
}

var _ ReviewProtectionReader = (*GitHubClient)(nil)

// ReadReviewProtection reads only classic required-review configuration. A 404
// is represented as zero requirements; it never proves that the branch lacks
// review protection. A 200 response must explicitly carry all four fields, and
// the approving-review count must be within GitHub's documented 0..6 range.
// Missing/null bypass allowances remain unknown. An explicit allowance object
// must contain all three non-null actor arrays and no unknown actor category.
// Redirects are rejected so the configured API origin remains the credential
// and identity boundary.
func (g *GitHubClient) ReadReviewProtection(ctx context.Context, repository, ref string) (ReviewProtection, error) {
	if !repositoryPath.MatchString(repository) || !validProtectionRef(ref) {
		return ReviewProtection{}, fmt.Errorf("invalid review protection identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return ReviewProtection{}, fmt.Errorf("invalid review protection identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/branches/%s/protection/required_pull_request_reviews", g.baseURL, repository, url.PathEscape(ref)), nil)
	if err != nil {
		return ReviewProtection{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return ReviewProtection{}, fmt.Errorf("read review protection: %w", err)
	}
	defer resp.Body.Close()
	out := ReviewProtection{Repository: repository, BaseRef: ref}
	if resp.StatusCode == http.StatusNotFound {
		return out, nil
	}
	if resp.StatusCode != http.StatusOK {
		return ReviewProtection{}, fmt.Errorf("read review protection: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return ReviewProtection{}, fmt.Errorf("invalid review protection body")
	}
	if hasNextCheckRunLink(resp.Header) {
		return ReviewProtection{}, fmt.Errorf("incomplete review protection")
	}
	// Validate duplicate keys throughout the document, including metadata and
	// actor objects that are deliberately excluded from the sanitized result.
	var document any
	strictErrors, err := strictjson.UnmarshalStrict(raw, &document, strictjson.DisallowDuplicateFields)
	if err != nil || len(strictErrors) != 0 {
		return ReviewProtection{}, fmt.Errorf("invalid review protection body")
	}
	var wire struct {
		Count     *int                       `json:"required_approving_review_count"`
		Dismiss   *bool                      `json:"dismiss_stale_reviews"`
		LastPush  *bool                      `json:"require_last_push_approval"`
		CodeOwner *bool                      `json:"require_code_owner_reviews"`
		Bypass    map[string]json.RawMessage `json:"bypass_pull_request_allowances"`
	}
	strictErrors, err = strictjson.UnmarshalStrict(raw, &wire, strictjson.DisallowDuplicateFields)
	if err != nil || len(strictErrors) != 0 {
		return ReviewProtection{}, fmt.Errorf("invalid review protection body")
	}
	if wire.Count == nil || *wire.Count < 0 || *wire.Count > 6 || wire.Dismiss == nil || wire.LastPush == nil || wire.CodeOwner == nil {
		return ReviewProtection{}, fmt.Errorf("incomplete review protection")
	}
	if wire.Bypass != nil {
		if len(wire.Bypass) != 3 {
			return ReviewProtection{}, fmt.Errorf("incomplete review bypass allowances")
		}
		var counts [3]int
		for i, category := range []string{"users", "teams", "apps"} {
			var actors []json.RawMessage
			value, exists := wire.Bypass[category]
			if !exists || json.Unmarshal(value, &actors) != nil || actors == nil {
				return ReviewProtection{}, fmt.Errorf("invalid review bypass allowances")
			}
			counts[i] = len(actors)
		}
		out.BypassAllowances = &ReviewBypassAllowances{Users: counts[0], Teams: counts[1], Apps: counts[2]}
	}
	out.RequiredApprovingReviewCount = *wire.Count
	out.DismissStaleReviews = *wire.Dismiss
	out.RequireLastPushApproval = *wire.LastPush
	out.RequireCodeOwnerReviews = *wire.CodeOwner
	return out, nil
}
