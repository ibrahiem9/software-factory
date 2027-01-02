package gitprovider

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CheckRun is the identity and terminal evidence of one GitHub check run.
// Status and Conclusion are preserved verbatim: the evaluator, not this
// provider, decides whether they are acceptable. A nil CompletedAt is valid
// evidence only in the sense that it cannot prove completion.
type CheckRun struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	HeadSHA     string     `json:"head_sha"`
	AppID       int64      `json:"app_id"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	CompletedAt *time.Time `json:"completed_at"`
}

type CheckRunReader interface {
	ReadCheckRuns(context.Context, string, string) ([]CheckRun, error)
}

var _ CheckRunReader = (*GitHubClient)(nil)

// ReadCheckRuns reads the complete first page of check runs for one exact
// commit. Pagination is deliberately not followed: a Link rel="next" means the
// result is incomplete and must not be mistaken for the full evidence set.
// Redirects are rejected so the configured API origin remains the credential
// and identity boundary.
func (g *GitHubClient) ReadCheckRuns(ctx context.Context, repository, sha string) ([]CheckRun, error) {
	if !repositoryPath.MatchString(repository) || !validCheckSHA(sha) {
		return nil, fmt.Errorf("invalid check run identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return nil, fmt.Errorf("invalid check run identity")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/commits/%s/check-runs?filter=all&per_page=100", g.baseURL, repository, sha), nil)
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
		return nil, fmt.Errorf("read check runs: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read check runs: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, fmt.Errorf("invalid check runs body")
	}
	var wire struct {
		TotalCount *int `json:"total_count"`
		CheckRuns  *[]struct {
			ID         int64      `json:"id"`
			Name       string     `json:"name"`
			HeadSHA    string     `json:"head_sha"`
			Status     string     `json:"status"`
			Conclusion string     `json:"conclusion"`
			Completed  *time.Time `json:"completed_at"`
			App        struct {
				ID int64 `json:"id"`
			} `json:"app"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode check runs: %w", err)
	}
	if wire.TotalCount == nil || wire.CheckRuns == nil || *wire.TotalCount < 0 || *wire.TotalCount > 100 || *wire.TotalCount != len(*wire.CheckRuns) {
		return nil, fmt.Errorf("incomplete or mismatched check runs")
	}
	if hasNextCheckRunLink(resp.Header) {
		return nil, fmt.Errorf("incomplete or mismatched check runs")
	}
	seen := make(map[int64]struct{}, len(*wire.CheckRuns))
	out := make([]CheckRun, 0, len(*wire.CheckRuns))
	for _, run := range *wire.CheckRuns {
		if run.ID <= 0 || strings.TrimSpace(run.Name) == "" || run.HeadSHA != sha || run.App.ID <= 0 {
			return nil, fmt.Errorf("incomplete or mismatched check runs")
		}
		if _, ok := seen[run.ID]; ok {
			return nil, fmt.Errorf("incomplete or mismatched check runs")
		}
		seen[run.ID] = struct{}{}
		out = append(out, CheckRun{
			ID:          run.ID,
			Name:        run.Name,
			HeadSHA:     run.HeadSHA,
			AppID:       run.App.ID,
			Status:      run.Status,
			Conclusion:  run.Conclusion,
			CompletedAt: run.Completed,
		})
	}
	return out, nil
}

func validCheckSHA(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 40 && s == strings.ToLower(s) && err == nil
}

// hasNextCheckRunLink reports a Link header advertising a next page. It only
// inspects the header; it never follows the advertised URL.
func hasNextCheckRunLink(h http.Header) bool {
	for _, header := range h.Values("Link") {
		for _, link := range strings.Split(header, ",") {
			for _, param := range strings.Split(link, ";") {
				param = strings.TrimSpace(param)
				if !strings.HasPrefix(strings.ToLower(param), "rel=") {
					continue
				}
				for _, rel := range strings.Fields(strings.Trim(strings.TrimSpace(param[4:]), `"`)) {
					if strings.EqualFold(rel, "next") {
						return true
					}
				}
			}
		}
	}
	return false
}
