package gitprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PRReview is the provider identity and submission evidence for one review.
// State and SubmittedAt are preserved verbatim because the evaluator decides
// whether they are acceptable; a nil SubmittedAt is retained as fail-closed
// evidence rather than filled in by this adapter.
type PRReview struct {
	ID          int64      `json:"id"`
	UserID      int64      `json:"user_id"`
	CommitSHA   string     `json:"commit_sha"`
	State       string     `json:"state"`
	SubmittedAt *time.Time `json:"submitted_at"`
}

// PRReviewReader reads provider-submitted review history for one exact PR.
type PRReviewReader interface {
	ReadPRReviews(context.Context, string, int) ([]PRReview, error)
}

var _ PRReviewReader = (*GitHubClient)(nil)

// ReadPRReviews reads the complete first page of reviews for one exact PR.
// Pagination is deliberately not followed: a Link rel="next" means the result
// is incomplete. Redirects are rejected so the configured API origin remains
// the credential and identity boundary.
func (g *GitHubClient) ReadPRReviews(ctx context.Context, repository string, number int) ([]PRReview, error) {
	if number <= 0 || !repositoryPath.MatchString(repository) {
		return nil, fmt.Errorf("invalid PR review identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return nil, fmt.Errorf("invalid PR review identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/pulls/%d/reviews?per_page=100", g.baseURL, repository, number), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return nil, fmt.Errorf("read PR reviews: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read PR reviews: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, fmt.Errorf("invalid PR reviews body")
	}
	if hasNextPRReviewLink(resp.Header) {
		return nil, fmt.Errorf("incomplete or invalid PR reviews")
	}
	var wire *[]struct {
		ID   int64 `json:"id"`
		User struct {
			ID int64 `json:"id"`
		} `json:"user"`
		CommitID  string     `json:"commit_id"`
		State     string     `json:"state"`
		Submitted *time.Time `json:"submitted_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode PR reviews: %w", err)
	}
	// A null document leaves the pointer nil, while [] produces a non-nil,
	// empty page. Reject null and non-array documents rather than treating them
	// as an empty review history.
	if wire == nil || len(*wire) > 100 {
		return nil, fmt.Errorf("incomplete or invalid PR reviews")
	}
	seen := make(map[int64]struct{}, len(*wire))
	out := make([]PRReview, 0, len(*wire))
	for _, review := range *wire {
		pending := strings.EqualFold(review.State, "PENDING")
		if review.ID <= 0 || review.User.ID <= 0 || strings.TrimSpace(review.State) == "" {
			return nil, fmt.Errorf("incomplete or invalid PR reviews")
		}
		// Commit IDs use the same exact full-lowercase SHA contract as check runs.
		if review.CommitID == "" {
			if !pending {
				return nil, fmt.Errorf("incomplete or invalid PR reviews")
			}
		} else if !validCheckSHA(review.CommitID) {
			return nil, fmt.Errorf("incomplete or invalid PR reviews")
		}
		if _, ok := seen[review.ID]; ok {
			return nil, fmt.Errorf("incomplete or invalid PR reviews")
		}
		seen[review.ID] = struct{}{}
		out = append(out, PRReview{
			ID:          review.ID,
			UserID:      review.User.ID,
			CommitSHA:   review.CommitID,
			State:       review.State,
			SubmittedAt: review.Submitted,
		})
	}
	return out, nil
}

// hasNextPRReviewLink reports a Link header advertising a next page. It only
// inspects the header; it never follows the advertised URL.
func hasNextPRReviewLink(h http.Header) bool {
	for _, header := range h.Values("Link") {
		for _, link := range strings.Split(header, ",") {
			for _, param := range strings.Split(link, ";") {
				param = strings.TrimSpace(param)
				name, value, ok := strings.Cut(param, "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(name), "rel") {
					continue
				}
				for _, rel := range strings.Fields(strings.Trim(strings.TrimSpace(value), `"`)) {
					if strings.EqualFold(rel, "next") {
						return true
					}
				}
			}
		}
	}
	return false
}
