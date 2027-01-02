package gitprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// GitCommit contains only the object identities needed to inspect a test merge.
// Parent order is preserved; the caller decides whether they bind the PR/base.
type GitCommit struct {
	SHA        string   `json:"sha"`
	TreeSHA    string   `json:"tree_sha"`
	ParentSHAs []string `json:"parent_shas"`
}

type GitCommitReader interface {
	ReadGitCommit(context.Context, string, string) (GitCommit, error)
}

var _ GitCommitReader = (*GitHubClient)(nil)

// ReadGitCommit reads one exact object, without following provider-returned URLs
// or redirects. This bounded adapter supports at most 100 distinct parents.
func (g *GitHubClient) ReadGitCommit(ctx context.Context, repository, sha string) (GitCommit, error) {
	if !repositoryPath.MatchString(repository) || !validGitCommitSHA(sha) {
		return GitCommit{}, fmt.Errorf("invalid Git commit identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return GitCommit{}, fmt.Errorf("invalid Git commit identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/git/commits/%s", g.baseURL, repository, sha), nil)
	if err != nil {
		return GitCommit{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return GitCommit{}, fmt.Errorf("read Git commit: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GitCommit{}, fmt.Errorf("read Git commit: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return GitCommit{}, fmt.Errorf("invalid Git commit body")
	}
	var wire struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
		Parents *[]struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return GitCommit{}, fmt.Errorf("decode Git commit: %w", err)
	}
	if wire.SHA != sha || !validGitCommitSHA(wire.Tree.SHA) || wire.Parents == nil || len(*wire.Parents) > 100 {
		return GitCommit{}, fmt.Errorf("incomplete or mismatched Git commit")
	}
	parents := make([]string, 0, len(*wire.Parents))
	seen := make(map[string]bool, len(*wire.Parents))
	for _, parent := range *wire.Parents {
		if !validGitCommitSHA(parent.SHA) || seen[parent.SHA] {
			return GitCommit{}, fmt.Errorf("incomplete or mismatched Git commit")
		}
		seen[parent.SHA] = true
		parents = append(parents, parent.SHA)
	}
	return GitCommit{SHA: wire.SHA, TreeSHA: wire.Tree.SHA, ParentSHAs: parents}, nil
}

func validGitCommitSHA(sha string) bool {
	return validCheckSHA(sha) && sha != strings.Repeat("0", 40)
}
