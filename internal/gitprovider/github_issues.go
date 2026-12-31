package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// IssueWriter publishes plan issues. Callers must serialize publication for a
// stable ID: GitHub does not provide an atomic create-if-absent operation.
type IssueWriter interface {
	EnsureIssue(ctx context.Context, owner, repo, stableID, title, body string) (Issue, error)
}

// IssueFinder recovers a previously attempted publication without risking a
// second create while an earlier provider request may still be in flight.
type IssueFinder interface {
	FindIssue(ctx context.Context, owner, repo, stableID, title, body string) (Issue, bool, error)
}

var _ IssueWriter = (*GitHubClient)(nil)
var _ IssueFinder = (*GitHubClient)(nil)

// EnsureIssue looks through open and closed issues before creating one. The
// immutable marker lets a later delivery recover a successful create whose
// response was lost. An ambiguous create error is returned without another POST.
// Existing content must match the approved proposal exactly.
func (g *GitHubClient) EnsureIssue(ctx context.Context, owner, repo, stableID, title, body string) (Issue, error) {
	issue, found, err := g.FindIssue(ctx, owner, repo, stableID, title, body)
	if err != nil || found {
		return issue, err
	}
	expectedBody := body + "\n\n<!-- factory-issue:" + stableID + " -->"
	path := fmt.Sprintf("/repos/%s/%s/issues", url.PathEscape(owner), url.PathEscape(repo))
	payload, err := json.Marshal(map[string]string{"title": title, "body": expectedBody})
	if err != nil {
		return Issue{}, err
	}
	resp, raw, err := g.do(ctx, http.MethodPost, path, payload)
	if err != nil {
		return Issue{}, err
	}
	if resp.StatusCode != http.StatusCreated {
		return Issue{}, fmt.Errorf("gitprovider: create factory issue: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var item githubIssue
	if err := json.Unmarshal(raw, &item); err != nil {
		return Issue{}, fmt.Errorf("gitprovider: decode created factory issue: %w", err)
	}
	if item.Number <= 0 || item.Title != title || item.Body != expectedBody || item.PullRequest != nil {
		return Issue{}, errors.New("gitprovider: created factory issue does not match approved content")
	}
	return Issue{Number: item.Number, Title: item.Title, Body: item.Body}, nil
}

// FindIssue looks for the exact approved content in the selected private
// repository, including closed issues. It never sends a POST; an absent result
// after an ambiguous publication must remain pending rather than be recreated.
func (g *GitHubClient) FindIssue(ctx context.Context, owner, repo, stableID, title, body string) (Issue, bool, error) {
	if stableID == "" || strings.ContainsAny(stableID, "<>\r\n\t ") {
		return Issue{}, false, errors.New("gitprovider: invalid factory issue ID")
	}
	// Intake readiness is historical evidence; recheck privacy before publishing
	// artifact excerpts if repository settings have changed since provisioning.
	if _, exists, err := g.FindPrivateRepo(ctx, owner, repo); err != nil {
		return Issue{}, false, err
	} else if !exists {
		return Issue{}, false, errors.New("gitprovider: selected private repository is missing")
	}
	marker := "<!-- factory-issue:" + stableID + " -->"
	expectedBody := body + "\n\n" + marker
	path := fmt.Sprintf("/repos/%s/%s/issues", url.PathEscape(owner), url.PathEscape(repo))
	for page := 1; ; page++ {
		q := url.Values{"state": {"all"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		resp, raw, err := g.do(ctx, http.MethodGet, path+"?"+q.Encode(), nil)
		if err != nil {
			return Issue{}, false, err
		}
		if resp.StatusCode != http.StatusOK {
			return Issue{}, false, fmt.Errorf("gitprovider: find factory issue: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var items []githubIssue
		if err := json.Unmarshal(raw, &items); err != nil {
			return Issue{}, false, fmt.Errorf("gitprovider: decode factory issue list: %w", err)
		}
		for _, item := range items {
			if item.PullRequest != nil || !strings.Contains(item.Body, marker) {
				continue
			}
			if item.Number <= 0 || item.Title != title || item.Body != expectedBody {
				return Issue{}, false, fmt.Errorf("gitprovider: factory issue %q conflicts with approved content", stableID)
			}
			return Issue{Number: item.Number, Title: item.Title, Body: item.Body}, true, nil
		}
		if len(items) < 100 && !strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
			break
		}
	}
	return Issue{}, false, nil
}
