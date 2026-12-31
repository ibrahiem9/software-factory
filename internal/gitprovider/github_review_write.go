package gitprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

var (
	// ErrReviewSelfApproval means GitHub refused an approval because the
	// configured reviewer token belongs to the PR author.
	ErrReviewSelfApproval = errors.New("gitprovider: reviewer cannot approve their own pull request")
	// ErrHeadMoved means GitHub refused a merge because the PR head no longer
	// matches the exact reviewed commit.
	ErrHeadMoved = errors.New("gitprovider: pull request head no longer matches the reviewed commit")
	// ErrPRNotMergeable means GitHub reported the PR is not currently mergeable.
	ErrPRNotMergeable = errors.New("gitprovider: pull request is not mergeable")
)

type PRReviewRequest struct {
	Repository string
	Number     int
	CommitSHA  string
	Event      string // APPROVE | REQUEST_CHANGES | COMMENT
	Body       string
}

type PRReviewResult struct {
	ID        int64
	UserID    int64
	UserLogin string
	State     string
	CommitSHA string
}

type PRReviewWriter interface {
	SubmitPRReview(context.Context, PRReviewRequest) (PRReviewResult, error)
}

type MergePRRequest struct {
	Repository    string
	Number        int
	SHA           string
	Method        string // merge | squash | rebase
	CommitTitle   string
	CommitMessage string
}

type MergePRResult struct {
	SHA     string
	Merged  bool
	Message string
}

type PRMerger interface {
	MergePR(context.Context, MergePRRequest) (MergePRResult, error)
}

var (
	_ PRReviewWriter = (*GitHubClient)(nil)
	_ PRMerger       = (*GitHubClient)(nil)
	_ PRFinder       = (*GitHubClient)(nil)
)

func validReviewRepository(repository string) bool {
	if !repositoryPath.MatchString(repository) {
		return false
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// SubmitPRReview posts one provider review bound to an exact commit. It never
// uses the GitHub "current head" shortcut, so a moved branch cannot receive a
// stale approval.
func (g *GitHubClient) SubmitPRReview(ctx context.Context, req PRReviewRequest) (PRReviewResult, error) {
	if !validReviewRepository(req.Repository) || req.Number <= 0 || !validCheckSHA(req.CommitSHA) || strings.TrimSpace(req.Body) == "" || len(req.Body) > 60000 {
		return PRReviewResult{}, fmt.Errorf("invalid PR review request")
	}
	switch req.Event {
	case "APPROVE", "REQUEST_CHANGES", "COMMENT":
	default:
		return PRReviewResult{}, fmt.Errorf("invalid PR review event %q", req.Event)
	}
	payload, err := json.Marshal(map[string]string{
		"commit_id": req.CommitSHA,
		"body":      req.Body,
		"event":     req.Event,
	})
	if err != nil {
		return PRReviewResult{}, fmt.Errorf("marshal PR review: %w", err)
	}
	reqHTTP, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/repos/%s/pulls/%d/reviews", g.baseURL, req.Repository, req.Number),
		bytes.NewReader(payload))
	if err != nil {
		return PRReviewResult{}, err
	}
	reqHTTP.Header.Set("Authorization", "Bearer "+g.token)
	reqHTTP.Header.Set("Accept", "application/vnd.github+json")
	reqHTTP.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	reqHTTP.Header.Set("Content-Type", "application/json")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := safeDo(&client, reqHTTP)
	if err != nil {
		return PRReviewResult{}, fmt.Errorf("submit PR review: %w", err)
	}
	defer resp.Body.Close()
	const maxBody = 1 << 20
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return PRReviewResult{}, fmt.Errorf("invalid PR review response body")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		msg := githubMessage(raw)
		if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(msg), "own pull request") {
			return PRReviewResult{}, ErrReviewSelfApproval
		}
		if msg != "" {
			return PRReviewResult{}, fmt.Errorf("submit PR review: HTTP %d: %s", resp.StatusCode, msg)
		}
		return PRReviewResult{}, fmt.Errorf("submit PR review: HTTP %d", resp.StatusCode)
	}
	var wire struct {
		ID     int64  `json:"id"`
		Commit string `json:"commit_id"`
		State  string `json:"state"`
		User   *struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return PRReviewResult{}, fmt.Errorf("decode PR review: %w", err)
	}
	if wire.ID <= 0 || wire.User == nil || wire.User.ID <= 0 || strings.TrimSpace(wire.User.Login) == "" || wire.Commit != req.CommitSHA || strings.TrimSpace(wire.State) == "" {
		return PRReviewResult{}, fmt.Errorf("incomplete or mismatched PR review response")
	}
	return PRReviewResult{
		ID:        wire.ID,
		UserID:    wire.User.ID,
		UserLogin: wire.User.Login,
		State:     wire.State,
		CommitSHA: wire.Commit,
	}, nil
}

// MergePR merges only the exact reviewed head SHA. GitHub refuses the request
// if the branch moved, and this client never retries with a fresh SHA.
func (g *GitHubClient) MergePR(ctx context.Context, req MergePRRequest) (MergePRResult, error) {
	if !validReviewRepository(req.Repository) || req.Number <= 0 || !validCheckSHA(req.SHA) {
		return MergePRResult{}, fmt.Errorf("invalid PR merge request")
	}
	method := req.Method
	if method == "" {
		method = "merge"
	}
	switch method {
	case "merge", "squash", "rebase":
	default:
		return MergePRResult{}, fmt.Errorf("invalid PR merge method %q", method)
	}
	body := map[string]string{
		"sha":          req.SHA,
		"merge_method": method,
	}
	if strings.TrimSpace(req.CommitTitle) != "" {
		body["commit_title"] = req.CommitTitle
	}
	if strings.TrimSpace(req.CommitMessage) != "" {
		body["commit_message"] = req.CommitMessage
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return MergePRResult{}, fmt.Errorf("marshal PR merge: %w", err)
	}
	reqHTTP, err := http.NewRequestWithContext(ctx, http.MethodPut,
		fmt.Sprintf("%s/repos/%s/pulls/%d/merge", g.baseURL, req.Repository, req.Number),
		bytes.NewReader(payload))
	if err != nil {
		return MergePRResult{}, err
	}
	reqHTTP.Header.Set("Authorization", "Bearer "+g.token)
	reqHTTP.Header.Set("Accept", "application/vnd.github+json")
	reqHTTP.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	reqHTTP.Header.Set("Content-Type", "application/json")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := safeDo(&client, reqHTTP)
	if err != nil {
		return MergePRResult{}, fmt.Errorf("merge PR: %w", err)
	}
	defer resp.Body.Close()
	const maxBody = 1 << 20
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return MergePRResult{}, fmt.Errorf("invalid PR merge response body")
	}
	if resp.StatusCode != http.StatusOK {
		msg := githubMessage(raw)
		lower := strings.ToLower(msg)
		if resp.StatusCode == http.StatusConflict || strings.Contains(lower, "head branch was modified") || strings.Contains(lower, "sha") && strings.Contains(lower, "does not match") {
			if msg != "" {
				return MergePRResult{}, fmt.Errorf("%w: %s", ErrHeadMoved, msg)
			}
			return MergePRResult{}, ErrHeadMoved
		}
		if resp.StatusCode == http.StatusMethodNotAllowed {
			if msg != "" {
				return MergePRResult{}, fmt.Errorf("%w: %s", ErrPRNotMergeable, msg)
			}
			return MergePRResult{}, ErrPRNotMergeable
		}
		if msg != "" {
			return MergePRResult{}, fmt.Errorf("merge PR: HTTP %d: %s", resp.StatusCode, msg)
		}
		return MergePRResult{}, fmt.Errorf("merge PR: HTTP %d", resp.StatusCode)
	}
	var wire struct {
		SHA     string `json:"sha"`
		Merged  bool   `json:"merged"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return MergePRResult{}, fmt.Errorf("decode PR merge: %w", err)
	}
	if !wire.Merged || !validCheckSHA(wire.SHA) {
		return MergePRResult{}, fmt.Errorf("incomplete or unsuccessful PR merge response")
	}
	return MergePRResult{SHA: wire.SHA, Merged: wire.Merged, Message: wire.Message}, nil
}

// githubMessage extracts GitHub's bounded top-level message field without
// returning arbitrary response bodies (which may contain private content).
func githubMessage(raw []byte) string {
	var wire struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return ""
	}
	msg := strings.TrimSpace(wire.Message)
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}
