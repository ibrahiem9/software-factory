package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// RepositoryProvisioner is an optional GitHub capability for ensuring that an
// organization-owned private repository exists. It is separate from Provider
// so consumers that only open PRs do not need repository administration rights.
type RepositoryProvisioner interface {
	EnsurePrivateRepo(ctx context.Context, ownerOrg, repoName string) (int64, error)
	FindPrivateRepo(ctx context.Context, ownerOrg, repoName string) (int64, bool, error)
}

var _ RepositoryProvisioner = (*GitHubClient)(nil)

func (g *GitHubClient) FindPrivateRepo(ctx context.Context, ownerOrg, repoName string) (int64, bool, error) {
	id, err := g.readRepository(ctx, "/repos/"+url.PathEscape(ownerOrg)+"/"+url.PathEscape(repoName), ownerOrg, repoName)
	if err == nil {
		return id, true, nil
	}
	var statusErr *repositoryStatusError
	if errors.As(err, &statusErr) && statusErr.status == http.StatusNotFound {
		return 0, false, nil
	}
	return 0, false, err
}

type githubRepository struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Private bool   `json:"private"`
	Owner   struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// EnsurePrivateRepo returns the stable GitHub numeric repository ID, creating
// the repository as private when it does not exist. If creation races with
// another request, a 422 is resolved by fetching and validating the existing
// repository.
func (g *GitHubClient) EnsurePrivateRepo(ctx context.Context, ownerOrg, repoName string) (int64, error) {
	if strings.TrimSpace(ownerOrg) == "" || strings.TrimSpace(repoName) == "" {
		return 0, fmt.Errorf("gitprovider: owner organization and repository name are required")
	}
	path := "/repos/" + url.PathEscape(ownerOrg) + "/" + url.PathEscape(repoName)
	id, err := g.readRepository(ctx, path, ownerOrg, repoName)
	if err == nil {
		return id, nil
	}
	var statusErr *repositoryStatusError
	if !errors.As(err, &statusErr) || statusErr.status != http.StatusNotFound {
		return 0, err
	}

	body, err := json.Marshal(map[string]any{"name": repoName, "private": true})
	if err != nil {
		return 0, fmt.Errorf("gitprovider: marshal repository request: %w", err)
	}
	resp, raw, err := g.do(ctx, http.MethodPost, "/orgs/"+url.PathEscape(ownerOrg)+"/repos", body)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode == http.StatusCreated {
		return decodePrivateRepository(raw, ownerOrg, repoName)
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		// Another request may have created it after our initial GET.
		return g.readRepository(ctx, path, ownerOrg, repoName)
	}
	return 0, fmt.Errorf("gitprovider: create repository %s/%s: HTTP %d: %s",
		ownerOrg, repoName, resp.StatusCode, strings.TrimSpace(string(raw)))
}

func (g *GitHubClient) readRepository(ctx context.Context, path, ownerOrg, repoName string) (int64, error) {
	resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, &repositoryStatusError{status: resp.StatusCode, message: fmt.Sprintf(
			"gitprovider: get repository %s/%s: HTTP %d: %s", ownerOrg, repoName, resp.StatusCode, strings.TrimSpace(string(raw)))}
	}
	return decodePrivateRepository(raw, ownerOrg, repoName)
}

func decodePrivateRepository(raw []byte, ownerOrg, repoName string) (int64, error) {
	var repo githubRepository
	if err := json.Unmarshal(raw, &repo); err != nil {
		return 0, fmt.Errorf("gitprovider: decode repository: %w", err)
	}
	if repo.ID <= 0 || !strings.EqualFold(repo.Name, repoName) || !strings.EqualFold(repo.Owner.Login, ownerOrg) {
		return 0, fmt.Errorf("gitprovider: repository response does not match requested %s/%s", ownerOrg, repoName)
	}
	if !repo.Private {
		return 0, fmt.Errorf("gitprovider: repository %s/%s is not private", ownerOrg, repoName)
	}
	return repo.ID, nil
}

// repositoryStatusError preserves the HTTP status while allowing callers to
// distinguish a missing repository from permission and server errors.
type repositoryStatusError struct {
	status  int
	message string
}

func (e *repositoryStatusError) Error() string { return e.message }
