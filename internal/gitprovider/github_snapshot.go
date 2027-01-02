package gitprovider

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// PRSnapshot is a point-in-time identity read, not branch-policy or merge proof.
type PRSnapshot struct {
	Repository     string `json:"repository"`
	Number         int    `json:"number"`
	HeadSHA        string `json:"head_sha"`
	BaseSHA        string `json:"base_sha"`
	BaseRef        string `json:"base_ref"`
	State          string `json:"state"`
	Draft          bool   `json:"draft"`
	Merged         bool   `json:"merged"`
	Mergeability   string `json:"mergeability"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	AuthorID       int64  `json:"author_id,omitempty"`
	AuthorLogin    string `json:"author_login,omitempty"`
}

type PRSnapshotReader interface {
	ReadPRSnapshot(context.Context, string, int) (PRSnapshot, error)
}

// PRFinder resolves the open pull request for one exact head/base branch pair.
type PRFinder interface {
	FindOpenPR(ctx context.Context, repository, headBranch, baseBranch string) (PRSnapshot, error)
}

// AuthenticatedUser is the provider identity behind the current token.
type AuthenticatedUser struct {
	ID    int64
	Login string
}

// AuthenticatedUserReader is optional: installation tokens cannot always read
// /user. When unavailable, callers verify the submitted review response instead.
type AuthenticatedUserReader interface {
	ReadAuthenticatedUser(ctx context.Context) (AuthenticatedUser, error)
}

var repositoryPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

var ErrPRNotFound = errors.New("gitprovider: no open pull request for branch pair")

// ReadPRSnapshot reads only the requested PR. Redirects are rejected so the
// configured API origin remains the credential and identity boundary.
func (g *GitHubClient) ReadPRSnapshot(ctx context.Context, repository string, number int) (PRSnapshot, error) {
	if !repositoryPath.MatchString(repository) || number <= 0 {
		return PRSnapshot{}, fmt.Errorf("invalid PR identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return PRSnapshot{}, fmt.Errorf("invalid repository")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/pulls/%d", g.baseURL, repository, number), nil)
	if err != nil {
		return PRSnapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return PRSnapshot{}, fmt.Errorf("read PR snapshot: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PRSnapshot{}, fmt.Errorf("read PR snapshot: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return PRSnapshot{}, fmt.Errorf("invalid PR snapshot body")
	}
	return parsePRSnapshot(raw, repository, number)
}

func parsePRSnapshot(raw []byte, repository string, number int) (PRSnapshot, error) {
	var pr struct {
		Number         int    `json:"number"`
		State          string `json:"state"`
		Draft          *bool  `json:"draft"`
		Merged         *bool  `json:"merged"`
		Mergeable      *bool  `json:"mergeable"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		Head           struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
		User *struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &pr); err != nil {
		return PRSnapshot{}, fmt.Errorf("decode PR snapshot: %w", err)
	}
	validSHA := func(s string) bool {
		_, err := hex.DecodeString(s)
		return len(s) == 40 && s == strings.ToLower(s) && err == nil
	}
	switch {
	case pr.Number != number:
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: number %d != %d", pr.Number, number)
	case !strings.EqualFold(pr.Base.Repo.FullName, repository):
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: repository %q != %q", pr.Base.Repo.FullName, repository)
	case !validSHA(pr.Head.SHA):
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: invalid head SHA")
	case !validSHA(pr.Base.SHA):
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: invalid base SHA")
	case pr.MergeCommitSHA != "" && (!validSHA(pr.MergeCommitSHA) || pr.MergeCommitSHA == strings.Repeat("0", 40)):
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: invalid merge commit SHA")
	case strings.TrimSpace(pr.Base.Ref) == "":
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: missing base ref")
	case pr.Draft == nil:
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: missing draft flag")
	case pr.Merged == nil:
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: missing merged flag")
	case pr.State != "open" && pr.State != "closed":
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: unknown state %q", pr.State)
	case *pr.Merged && pr.State != "closed":
		return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: merged PR is not closed")
	}
	mergeability := "unknown"
	if pr.Mergeable != nil {
		mergeability = "conflicting"
		if *pr.Mergeable {
			mergeability = "mergeable"
		}
	}
	var authorID int64
	var authorLogin string
	if pr.User != nil {
		if pr.User.ID < 0 {
			return PRSnapshot{}, fmt.Errorf("incomplete or mismatched PR snapshot: invalid author ID")
		}
		authorID = pr.User.ID
		authorLogin = pr.User.Login
	}
	return PRSnapshot{Repository: repository, Number: number, HeadSHA: pr.Head.SHA, BaseSHA: pr.Base.SHA, BaseRef: pr.Base.Ref, State: pr.State, Draft: *pr.Draft, Merged: *pr.Merged, Mergeability: mergeability, MergeCommitSHA: pr.MergeCommitSHA, AuthorID: authorID, AuthorLogin: authorLogin}, nil
}

// FindOpenPR returns the single open PR for the exact head/base branch pair.
func (g *GitHubClient) FindOpenPR(ctx context.Context, repository, headBranch, baseBranch string) (PRSnapshot, error) {
	if !repositoryPath.MatchString(repository) || !validBranchName(headBranch) || !validBranchName(baseBranch) {
		return PRSnapshot{}, fmt.Errorf("invalid PR branch identity")
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return PRSnapshot{}, fmt.Errorf("invalid PR branch identity")
		}
	}
	owner, _, _ := strings.Cut(repository, "/")
	q := url.Values{}
	q.Set("state", "open")
	q.Set("head", owner+":"+headBranch)
	q.Set("base", baseBranch)
	q.Set("per_page", "100")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/pulls?%s", g.baseURL, repository, q.Encode()), nil)
	if err != nil {
		return PRSnapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return PRSnapshot{}, fmt.Errorf("find open PR: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PRSnapshot{}, fmt.Errorf("find open PR: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return PRSnapshot{}, fmt.Errorf("invalid open PR list body")
	}
	if hasNextCheckRunLink(resp.Header) {
		return PRSnapshot{}, fmt.Errorf("incomplete or ambiguous open PR list")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return PRSnapshot{}, fmt.Errorf("decode open PR list: invalid array")
	}
	var matches []int
	for _, rawItem := range items {
		var identity struct {
			Number int `json:"number"`
			Head   struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		if err := json.Unmarshal(rawItem, &identity); err != nil || identity.Number <= 0 {
			return PRSnapshot{}, fmt.Errorf("decode open PR list: invalid item")
		}
		if identity.Head.Ref != headBranch || identity.Base.Ref != baseBranch {
			continue
		}
		matches = append(matches, identity.Number)
	}
	if len(matches) != 1 {
		if len(matches) == 0 {
			return PRSnapshot{}, ErrPRNotFound
		}
		return PRSnapshot{}, fmt.Errorf("expected one open PR for %s -> %s, found %d", headBranch, baseBranch, len(matches))
	}
	// The list endpoint omits/nullable some fields (notably merged); resolve
	// the matched PR through the strict single-PR snapshot reader.
	return g.ReadPRSnapshot(ctx, repository, matches[0])
}

// ReadAuthenticatedUser returns the user identity behind a user/PAT token.
// Installation tokens may receive 403 here; callers treat that as unknown.
func (g *GitHubClient) ReadAuthenticatedUser(ctx context.Context) (AuthenticatedUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.baseURL+"/user", nil)
	if err != nil {
		return AuthenticatedUser{}, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := g.safeDoRetry(&client, req)
	if err != nil {
		return AuthenticatedUser{}, fmt.Errorf("read authenticated user: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return AuthenticatedUser{}, fmt.Errorf("read authenticated user: HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return AuthenticatedUser{}, fmt.Errorf("invalid authenticated user body")
	}
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := json.Unmarshal(raw, &user); err != nil || user.ID <= 0 || strings.TrimSpace(user.Login) == "" {
		return AuthenticatedUser{}, fmt.Errorf("incomplete authenticated user")
	}
	return AuthenticatedUser{ID: user.ID, Login: user.Login}, nil
}

func validBranchName(s string) bool {
	if s == "" || len(s) > 250 || s == "@" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") || strings.Contains(s, "@{") || strings.ContainsAny(s, " ~^:?*[\\\x00\x7f") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
