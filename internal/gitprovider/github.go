package gitprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GitHubClient opens PRs and reads issues against GitHub's REST API
// (api.github.com). It is the real-GitHub counterpart of GiteaClient (B8a — the
// local-mode harness pointed at a real repo). Differences from Gitea: a Bearer
// PAT instead of `token <tok>`, the api.github.com host with no /api/v1 prefix,
// and a 422 (not 409) when a PR for the same head→base already exists.
//
// Auth is a fine-grained personal access token (contents + pull-requests +
// issues). The same token is used by the worker's go-git push (as
// x-access-token basic-auth); this client only needs the API scope.
type GitHubClient struct {
	baseURL string // API root; defaults to https://api.github.com
	token   string
	http    *http.Client

	// Bounded retry policy for idempotent reads; zero values select the
	// defaults in github_retry.go. Tests override these to stay deterministic.
	retryMaxAttempts int
	retryBaseDelay   time.Duration
	sleep            func(context.Context, time.Duration) error
}

var (
	_ Provider            = (*GitHubClient)(nil)
	_ IssueReader         = (*GitHubClient)(nil)
	_ IssueLister         = (*GitHubClient)(nil)
	_ AllOpenIssuesLister = (*GitHubClient)(nil)
)

// DefaultGitHubAPIBaseURL is used when NewGitHub is given an empty baseURL.
const DefaultGitHubAPIBaseURL = "https://api.github.com"

// NewGitHub builds a client. baseURL is the API root (GIT_BASE_URL); empty means
// the public api.github.com (GitHub Enterprise would pass https://HOST/api/v3).
// A nil httpClient uses a client with a sane timeout.
func NewGitHub(baseURL, token string, httpClient *http.Client) *GitHubClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultGitHubAPIBaseURL
	}
	return &GitHubClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    httpClient,
	}
}

// githubPR is the subset of GitHub's PR JSON we consume. Shape matches Gitea's
// (number/html_url/state/head.ref/base.ref).
type githubPR struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Head    struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type githubIssue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	// PullRequest is present (non-null) only when this "issue" is actually a PR.
	// GitHub's /issues endpoint returns both; we use its presence to filter PRs
	// out of the listing.
	PullRequest *struct{} `json:"pull_request"`
}

// GetIssue fetches one issue's title + body. Implements IssueReader.
func (g *GitHubClient) GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number)
	resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Issue{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Issue{}, fmt.Errorf("gitprovider: get issue %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var iss githubIssue
	if err := json.Unmarshal(raw, &iss); err != nil {
		return Issue{}, fmt.Errorf("gitprovider: decode issue: %w", err)
	}
	return Issue{Number: iss.Number, Title: iss.Title, Body: iss.Body}, nil
}

// ListOpenIssuesByLabel returns the repo's open issues carrying label. GitHub's
// /issues endpoint mixes in pull requests (a PR is an issue); those are filtered
// out via the pull_request marker. Implements IssueLister.
func (g *GitHubClient) ListOpenIssuesByLabel(ctx context.Context, owner, repo, label string) ([]Issue, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("labels", label)
	return g.listOpenIssues(ctx, owner, repo, q)
}

// ListAllOpenIssues returns every open issue in the repo regardless of labels.
// GitHub's /issues endpoint mixes in pull requests (a PR is an issue); those are
// filtered out via the pull_request marker. Implements AllOpenIssuesLister.
func (g *GitHubClient) ListAllOpenIssues(ctx context.Context, owner, repo string) ([]Issue, error) {
	q := url.Values{}
	q.Set("state", "open")
	return g.listOpenIssues(ctx, owner, repo, q)
}

func (g *GitHubClient) listOpenIssues(ctx context.Context, owner, repo string, q url.Values) ([]Issue, error) {
	out := make([]Issue, 0)
	for page := 1; ; page++ {
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		path := fmt.Sprintf("/repos/%s/%s/issues?%s", owner, repo, q.Encode())
		resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("gitprovider: list issues %s: HTTP %d: %s",
				path, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var items []githubIssue
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("gitprovider: decode issue list: %w", err)
		}
		for _, it := range items {
			if it.PullRequest != nil {
				continue // a PR, not an issue
			}
			labels := make([]string, 0, len(it.Labels))
			for _, l := range it.Labels {
				labels = append(labels, l.Name)
			}
			out = append(out, Issue{Number: it.Number, Title: it.Title, Body: it.Body, Labels: labels})
		}
		if len(items) < 100 && !strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
			break
		}
	}
	return out, nil
}

// OpenPR creates the PR. GitHub answers 422 (not Gitea's 409) when a PR for the
// same head→base already exists; in that case it is looked up and returned, so
// the dispatcher's single infra-error job retry does not fail on a duplicate.
func (g *GitHubClient) OpenPR(ctx context.Context, req OpenPRRequest) (PullRequest, error) {
	body, err := json.Marshal(map[string]string{
		"title": req.Title,
		"body":  req.Body,
		"head":  req.Head,
		"base":  req.Base,
	})
	if err != nil {
		return PullRequest{}, fmt.Errorf("gitprovider: marshal pr: %w", err)
	}

	path := fmt.Sprintf("/repos/%s/%s/pulls", req.Owner, req.Repo)
	resp, raw, err := g.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return PullRequest{}, err
	}

	switch resp.StatusCode {
	case http.StatusCreated:
		var pr githubPR
		if err := json.Unmarshal(raw, &pr); err != nil {
			return PullRequest{}, fmt.Errorf("gitprovider: decode pr: %w", err)
		}
		return PullRequest{Number: pr.Number, URL: pr.HTMLURL, State: pr.State}, nil
	case http.StatusUnprocessableEntity:
		// 422 — most commonly "A pull request already exists for owner:head".
		// Look it up so a retry is idempotent. (A genuinely invalid request also
		// returns 422; findOpenPR then surfaces a not-found error, which is the
		// right signal.)
		return g.findOpenPR(ctx, req)
	default:
		return PullRequest{}, fmt.Errorf("gitprovider: open pr %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

// findOpenPR uses GitHub's head/base query filter (head is qualified as
// owner:branch) to fetch the existing open PR for this head→base.
func (g *GitHubClient) findOpenPR(ctx context.Context, req OpenPRRequest) (PullRequest, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("head", req.Owner+":"+req.Head)
	q.Set("base", req.Base)
	q.Set("per_page", "50")
	path := fmt.Sprintf("/repos/%s/%s/pulls?%s", req.Owner, req.Repo, q.Encode())
	resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return PullRequest{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return PullRequest{}, fmt.Errorf("gitprovider: list prs %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var prs []githubPR
	if err := json.Unmarshal(raw, &prs); err != nil {
		return PullRequest{}, fmt.Errorf("gitprovider: decode pr list: %w", err)
	}
	for _, pr := range prs {
		if pr.Head.Ref == req.Head && pr.Base.Ref == req.Base {
			return PullRequest{Number: pr.Number, URL: pr.HTMLURL, State: pr.State}, nil
		}
	}
	return PullRequest{}, fmt.Errorf("gitprovider: open pr for %s→%s rejected (422) and no matching open PR found",
		req.Head, req.Base)
}

// do issues one request and reads the whole body. The caller inspects
// resp.StatusCode; resp.Body is already closed.
func (g *GitHubClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, g.baseURL+path, rdr)
	if err != nil {
		return nil, nil, fmt.Errorf("gitprovider: new request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+g.token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if idempotentRead(method) {
		return g.doReadWithRetry(httpReq)
	}
	resp, err := safeDo(g.http, httpReq)
	if err != nil {
		return nil, nil, fmt.Errorf("gitprovider: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("gitprovider: read %s %s body: %w", method, path, err)
	}
	return resp, raw, nil
}
