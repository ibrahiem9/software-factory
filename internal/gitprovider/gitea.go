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
	"time"
)

// GiteaClient opens PRs against an in-cluster Gitea via its REST API
// (/api/v1/repos/{owner}/{repo}/pulls). Auth is a personal/bot access token in
// the `Authorization: token <tok>` header — the same shape the bootstrap script
// uses, swapped from basic-auth to a token for the worker's runtime identity.
type GiteaClient struct {
	baseURL string // e.g. http://gitea-http.agent-system:3000 (no /api/v1 suffix)
	token   string
	http    *http.Client
}

var (
	_ Provider    = (*GiteaClient)(nil)
	_ IssueReader = (*GiteaClient)(nil)
	_ IssueLister = (*GiteaClient)(nil)
)

// NewGitea builds a client. baseURL is the Gitea root (the GIT_BASE_URL config
// value); the /api/v1 prefix is appended internally. A nil httpClient uses a
// client with a sane timeout.
func NewGitea(baseURL, token string, httpClient *http.Client) *GiteaClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &GiteaClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    httpClient,
	}
}

// giteaPR is the subset of Gitea's PR JSON we consume.
type giteaPR struct {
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

// giteaIssue is the subset of Gitea's issue JSON the run prompt consumes.
type giteaIssue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// GetIssue fetches one issue's title + body (A17 — the run prompt's task
// context). Implements gitprovider.IssueReader.
func (g *GiteaClient) GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error) {
	path := fmt.Sprintf("/api/v1/repos/%s/%s/issues/%d", owner, repo, number)
	resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Issue{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Issue{}, fmt.Errorf("gitprovider: get issue %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var iss giteaIssue
	if err := json.Unmarshal(raw, &iss); err != nil {
		return Issue{}, fmt.Errorf("gitprovider: decode issue: %w", err)
	}
	return Issue{Number: iss.Number, Title: iss.Title, Body: iss.Body}, nil
}

// ListOpenIssuesByLabel returns the repo's open issues carrying label.
// type=issues asks Gitea to exclude pull requests from the result. Implements
// IssueLister.
func (g *GiteaClient) ListOpenIssuesByLabel(ctx context.Context, owner, repo, label string) ([]Issue, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("labels", label)
	q.Set("type", "issues")
	q.Set("limit", "100")
	path := fmt.Sprintf("/api/v1/repos/%s/%s/issues?%s", owner, repo, q.Encode())
	resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitprovider: list issues %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var items []giteaIssue
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("gitprovider: decode issue list: %w", err)
	}
	out := make([]Issue, 0, len(items))
	for _, it := range items {
		labels := make([]string, 0, len(it.Labels))
		for _, l := range it.Labels {
			labels = append(labels, l.Name)
		}
		out = append(out, Issue{Number: it.Number, Title: it.Title, Body: it.Body, Labels: labels})
	}
	return out, nil
}

// OpenPR creates the PR. If one already exists for the same head→base (Gitea
// answers 409), it is looked up and returned, so the dispatcher's single
// infra-error job retry does not fail on a duplicate.
func (g *GiteaClient) OpenPR(ctx context.Context, req OpenPRRequest) (PullRequest, error) {
	body, err := json.Marshal(map[string]string{
		"title": req.Title,
		"body":  req.Body,
		"head":  req.Head,
		"base":  req.Base,
	})
	if err != nil {
		return PullRequest{}, fmt.Errorf("gitprovider: marshal pr: %w", err)
	}

	path := fmt.Sprintf("/api/v1/repos/%s/%s/pulls", req.Owner, req.Repo)
	resp, raw, err := g.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return PullRequest{}, err
	}

	switch resp.StatusCode {
	case http.StatusCreated:
		var pr giteaPR
		if err := json.Unmarshal(raw, &pr); err != nil {
			return PullRequest{}, fmt.Errorf("gitprovider: decode pr: %w", err)
		}
		return PullRequest{Number: pr.Number, URL: pr.HTMLURL, State: pr.State}, nil
	case http.StatusConflict:
		// A PR for this head→base already exists; find and return it.
		return g.findOpenPR(ctx, req)
	default:
		return PullRequest{}, fmt.Errorf("gitprovider: open pr %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

// findOpenPR lists open PRs and returns the one matching head→base.
func (g *GiteaClient) findOpenPR(ctx context.Context, req OpenPRRequest) (PullRequest, error) {
	path := fmt.Sprintf("/api/v1/repos/%s/%s/pulls?state=open&limit=50", req.Owner, req.Repo)
	resp, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return PullRequest{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return PullRequest{}, fmt.Errorf("gitprovider: list prs %s: HTTP %d: %s",
			path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var prs []giteaPR
	if err := json.Unmarshal(raw, &prs); err != nil {
		return PullRequest{}, fmt.Errorf("gitprovider: decode pr list: %w", err)
	}
	for _, pr := range prs {
		if pr.Head.Ref == req.Head && pr.Base.Ref == req.Base {
			return PullRequest{Number: pr.Number, URL: pr.HTMLURL, State: pr.State}, nil
		}
	}
	return PullRequest{}, fmt.Errorf("gitprovider: PR for %s→%s reported as existing (409) but not found in open PRs",
		req.Head, req.Base)
}

// do issues one request and reads the whole body. The caller inspects
// resp.StatusCode; resp.Body is already closed.
func (g *GiteaClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, g.baseURL+path, rdr)
	if err != nil {
		return nil, nil, fmt.Errorf("gitprovider: new request: %w", err)
	}
	httpReq.Header.Set("Authorization", "token "+g.token)
	httpReq.Header.Set("Accept", "application/json")
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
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
