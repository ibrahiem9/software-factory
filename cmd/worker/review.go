package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	"github.com/ibrahiem9/software-factory-public/internal/githubapp"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/metrics"
	"github.com/ibrahiem9/software-factory-public/internal/review"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
	"github.com/ibrahiem9/software-factory-public/prompts"
)

const maxReviewDiffBytes = 180 << 10

// runReview executes a fresh-context kind='review' Job. It resolves the open PR
// for the task branch, checks out the exact PR head SHA, asks the configured
// model adapter for a structured adversarial verdict, submits the corresponding
// provider review from the configured reviewer identity, and records the verdict
// for the orchestrator's deterministic merge gate.
func runReview(
	ctx context.Context,
	cfg *config.Config,
	store *worker.PGStore,
	wMetrics *metrics.Worker,
	jobID, taskID uuid.UUID,
	checkAction func(context.Context) error,
) error {
	owner, repoName := os.Getenv("REPO_OWNER"), os.Getenv("REPO_NAME")
	branch := os.Getenv("TASK_BRANCH")
	baseBranch := orDefault(os.Getenv("BASE_BRANCH"), "main")
	issueNum, _ := strconv.Atoi(os.Getenv("ISSUE_NUMBER"))
	workDir := orDefault(os.Getenv("WORKDIR"), ".")
	if owner == "" || repoName == "" || branch == "" {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return errors.New("review: REPO_OWNER, REPO_NAME and TASK_BRANCH are required")
	}
	repository := owner + "/" + repoName

	reviewToken, err := resolveReviewToken(ctx, cfg)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return err
	}
	readToken := reviewToken
	if readToken == "" || reviewToken == "" {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return errors.New("review: GIT_TOKEN or REVIEW_GIT_TOKEN is required")
	}
	readProv, err := buildGitProvider(cfg, readToken)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return err
	}
	reviewProv, err := buildGitProvider(cfg, reviewToken)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return err
	}
	finder, ok := reviewProv.(gitprovider.PRFinder)
	if !ok {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return errors.New("review: configured git provider does not support finding open pull requests")
	}
	writer, ok := reviewProv.(gitprovider.PRReviewWriter)
	if !ok {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return errors.New("review: configured git provider does not support submitting PR reviews")
	}

	if err := checkAction(ctx); err != nil {
		return err
	}
	snapshot, err := finder.FindOpenPR(ctx, repository, branch, baseBranch)
	if err != nil {
		state := worker.TaskInfraError
		if errors.Is(err, gitprovider.ErrPRNotFound) {
			state = worker.TaskReviewFailed
		}
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, state)
		return fmt.Errorf("review: find open PR: %w", err)
	}
	if snapshot.State != "open" || snapshot.Draft || snapshot.Merged {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return fmt.Errorf("review: PR #%d is not open, ready and unmerged", snapshot.Number)
	}
	if err := checkAction(ctx); err != nil {
		return err
	}
	if err := worker.EnsureReviewCheckout(ctx, worker.ReviewCheckoutOptions{
		CheckAction: checkAction,
		WorkDir:     workDir,
		GitBaseURL:  cfg.GitCloneBaseURL,
		Owner:       owner,
		Repo:        repoName,
		Branch:      branch,
		BaseBranch:  snapshot.BaseRef,
		ExpectedSHA: snapshot.HeadSHA,
		GitUser:     orDefault(os.Getenv("GIT_USER"), "agent"),
		GitToken:    readToken,
	}); err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return fmt.Errorf("review: checkout: %w", err)
	}

	var issueTitle, issueBody string
	if issueNum > 0 {
		if reader, ok := readProv.(gitprovider.IssueReader); ok {
			iss, err := reader.GetIssue(ctx, owner, repoName, issueNum)
			if err != nil {
				fmt.Fprintf(os.Stderr, "worker: review: fetch issue #%d (continuing without issue body): %v\n", issueNum, err)
			} else {
				issueTitle, issueBody = iss.Title, iss.Body
			}
		}
	}
	if issueTitle == "" {
		issueTitle = fmt.Sprintf("issue #%d", issueNum)
	}
	diff, truncated, err := reviewDiff(ctx, workDir, snapshot.BaseRef)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskInfraError)
		return fmt.Errorf("review: diff: %w", err)
	}

	verdictPath := os.Getenv("REVIEW_VERDICT_PATH")
	if verdictPath == "" {
		verdictPath = filepath.Join(filepath.Dir(filepath.Clean(workDir)), "review-verdict.json")
	}
	if err := os.Remove(verdictPath); err != nil && !os.IsNotExist(err) {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskInfraError)
		return fmt.Errorf("review: clear old verdict file: %w", err)
	}
	round, err := parseIntDefault("REVIEW_ROUND", 1)
	if err != nil || round < 1 {
		round = 1
	}
	minConfidence := 0.8
	if raw := os.Getenv("REVIEW_MIN_CONFIDENCE"); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed > 0 && parsed <= 1 {
			minConfidence = parsed
		}
	}
	prompt := prompts.RenderReview(prompts.ReviewData{
		RepoFullName:  repository,
		IssueNumber:   issueNum,
		IssueTitle:    issueTitle,
		IssueBody:     issueBody,
		PullRequest:   snapshot.Number,
		Branch:        branch,
		BaseBranch:    snapshot.BaseRef,
		HeadSHA:       snapshot.HeadSHA,
		BaseSHA:       snapshot.BaseSHA,
		Diff:          diff,
		DiffTruncated: truncated,
		VerdictPath:   verdictPath,
		ReviewRound:   round,
	})

	out, err := worker.Run(ctx, worker.Options{
		JobID:        jobID,
		TaskID:       taskID,
		CheckAction:  checkAction,
		Adapter:      cfg.RuntimeAdapter,
		Prompt:       prompt,
		WorkDir:      workDir,
		AllowedTools: os.Getenv("ALLOWED_TOOLS"),
	}, store)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskInfraError)
		return fmt.Errorf("review: model run: %w", err)
	}
	switch {
	case out.Halted:
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskHalted)
		return nil
	case out.RateLimited:
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskRateLimited)
		return nil
	case out.ResultCode != "":
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return fmt.Errorf("review: model reported %s", out.ResultCode)
	}

	if err := checkAction(ctx); err != nil {
		return err
	}
	after, err := finder.FindOpenPR(ctx, repository, branch, baseBranch)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskInfraError)
		return fmt.Errorf("review: re-read PR after model run: %w", err)
	}
	if !sameReviewTarget(snapshot, after) {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return errors.New("review: PR identity moved during review; refusing to submit a stale verdict")
	}

	verdict, err := review.DecodeFile(verdictPath)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return fmt.Errorf("review: verdict: %w", err)
	}
	ev, err := review.Evaluate(verdict, minConfidence)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskReviewFailed)
		return fmt.Errorf("review: evaluate verdict: %w", err)
	}

	authorID := snapshot.AuthorID
	reviewerKnownID := int64(0)
	if reader, ok := reviewProv.(gitprovider.AuthenticatedUserReader); ok {
		if user, err := reader.ReadAuthenticatedUser(ctx); err == nil {
			reviewerKnownID = user.ID
		}
	}
	sameIdentity := authorID > 0 && reviewerKnownID > 0 && authorID == reviewerKnownID
	if sameIdentity {
		ev.Decision = review.DecisionHumanReview
		ev.Event = review.EventComment
		ev.Reasons = append(ev.Reasons, "reviewer identity equals the PR author; an independent approver is required")
	}

	var providerReviewID *int64
	var providerReviewerID *int64
	var providerReviewerLogin, providerReviewState string
	body := review.FormatBody(verdict, ev)
	if err := checkAction(ctx); err != nil {
		return err
	}
	result, submitErr := writer.SubmitPRReview(ctx, gitprovider.PRReviewRequest{
		Repository: repository,
		Number:     snapshot.Number,
		CommitSHA:  snapshot.HeadSHA,
		Event:      ev.Event,
		Body:       body,
	})
	if errors.Is(submitErr, gitprovider.ErrReviewSelfApproval) {
		// The token belongs to the PR author. Never claim approval: downgrade to
		// a human-review escalation and try a non-approving COMMENT review.
		ev.Decision = review.DecisionHumanReview
		ev.Event = review.EventComment
		ev.Reasons = append(ev.Reasons, "provider refused approval from the PR author identity")
		body = review.FormatBody(verdict, ev)
		result, submitErr = writer.SubmitPRReview(ctx, gitprovider.PRReviewRequest{
			Repository: repository,
			Number:     snapshot.Number,
			CommitSHA:  snapshot.HeadSHA,
			Event:      ev.Event,
			Body:       body,
		})
		if submitErr != nil {
			fmt.Fprintf(os.Stderr, "worker: review: advisory COMMENT review failed (recording escalation only): %v\n", submitErr)
			submitErr = nil
		}
	}
	if sameIdentity && submitErr != nil {
		fmt.Fprintf(os.Stderr, "worker: review: self-identity advisory review failed (recording escalation only): %v\n", submitErr)
		submitErr = nil
	}
	if submitErr != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskInfraError)
		return fmt.Errorf("review: submit provider review: %w", submitErr)
	}
	if result.ID > 0 {
		if authorID > 0 && result.UserID == authorID {
			ev.Decision = review.DecisionHumanReview
			ev.Reasons = append(ev.Reasons, "provider recorded the review from the PR author identity")
		}
		id, userID := result.ID, result.UserID
		providerReviewID, providerReviewerID = &id, &userID
		providerReviewerLogin, providerReviewState = result.UserLogin, result.State
	}

	state := worker.TaskReviewHumanReview
	switch ev.Decision {
	case review.DecisionApprove:
		state = worker.TaskReviewPassed
	case review.DecisionRequestChanges:
		state = worker.TaskReviewChangesRequested
	}
	findingsJSON, err := review.MarshalFindings(verdict.Findings)
	if err != nil {
		_ = finishReviewFailure(ctx, store, wMetrics, jobID, worker.TaskInfraError)
		return err
	}
	rec := worker.ReviewRecord{
		TaskID:                taskID,
		JobID:                 jobID,
		Repository:            repository,
		PullRequest:           snapshot.Number,
		HeadSHA:               snapshot.HeadSHA,
		BaseSHA:               snapshot.BaseSHA,
		BaseRef:               snapshot.BaseRef,
		Decision:              ev.Decision,
		Risk:                  verdict.Risk,
		Confidence:            *verdict.Confidence,
		Summary:               verdict.Summary,
		FindingsJSON:          findingsJSON,
		ProviderReviewID:      providerReviewID,
		ProviderReviewerID:    providerReviewerID,
		ProviderReviewerLogin: providerReviewerLogin,
		ProviderReviewState:   providerReviewState,
	}
	if err := store.RecordReviewAndFinishJob(ctx, rec, worker.JobStatusForState(state), state); err != nil {
		return err
	}
	wMetrics.RunFinished(state, 0)
	payload := map[string]any{
		"component":            "worker",
		"job_mode":             "review",
		"job_id":               jobID.String(),
		"task_id":              taskID.String(),
		"task_state":           state,
		"pr_number":            snapshot.Number,
		"head_sha":             snapshot.HeadSHA,
		"decision":             ev.Decision,
		"risk":                 verdict.Risk,
		"confidence":           *verdict.Confidence,
		"provider_review_id":   providerReviewID,
		"provider_reviewer_id": providerReviewerID,
		"provider_state":       providerReviewState,
	}
	_ = json.NewEncoder(os.Stdout).Encode(payload)
	return nil
}

func resolveReviewToken(ctx context.Context, cfg *config.Config) (string, error) {
	appID := os.Getenv("REVIEW_APP_ID")
	installID := os.Getenv("REVIEW_APP_INSTALLATION_ID")
	keyPath := os.Getenv("REVIEW_APP_PRIVATE_KEY_PATH")
	if appID != "" || installID != "" {
		if appID == "" || installID == "" || keyPath == "" {
			return "", errors.New("review: REVIEW_APP_ID, REVIEW_APP_INSTALLATION_ID and REVIEW_APP_PRIVATE_KEY_PATH are all required for GitHub App auth")
		}
		key, err := os.ReadFile(keyPath)
		if err != nil {
			return "", fmt.Errorf("review: read GitHub App private key: %w", err)
		}
		src, err := githubapp.New(cfg.GitBaseURL, appID, installID, key, nil)
		if err != nil {
			return "", err
		}
		token, _, err := src.InstallationToken(ctx)
		if err != nil {
			return "", err
		}
		return token, nil
	}
	if token := os.Getenv("REVIEW_GIT_TOKEN"); token != "" {
		return token, nil
	}
	return os.Getenv("GIT_TOKEN"), nil
}

func finishReviewFailure(ctx context.Context, store *worker.PGStore, wMetrics *metrics.Worker, jobID uuid.UUID, state string) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	wMetrics.RunFinished(state, 0)
	if err := store.FinishJob(ctx, jobID, worker.JobStatusForState(state), state); err != nil {
		fmt.Fprintf(os.Stderr, "worker: review: recording %s outcome: %v\n", state, err)
		return err
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"component": "worker", "job_mode": "review", "job_id": jobID.String(), "task_state": state,
	})
	return nil
}

func sameReviewTarget(a, b gitprovider.PRSnapshot) bool {
	return a.Repository == b.Repository && a.Number == b.Number &&
		a.HeadSHA == b.HeadSHA && a.BaseSHA == b.BaseSHA && a.BaseRef == b.BaseRef &&
		a.State == b.State && a.Draft == b.Draft && a.Merged == b.Merged
}

func reviewDiff(ctx context.Context, workDir, baseRef string) (string, bool, error) {
	base := "origin/" + baseRef
	stat, err := exec.CommandContext(ctx, "git", "-C", workDir, "diff", "--stat", base+"...HEAD").CombinedOutput()
	if err != nil {
		return "", false, fmt.Errorf("git diff --stat: %w: %s", err, strings.TrimSpace(string(stat)))
	}
	diff, err := exec.CommandContext(ctx, "git", "-C", workDir, "diff", "--no-color", "--unified=40", base+"...HEAD").CombinedOutput()
	if err != nil {
		return "", false, fmt.Errorf("git diff: %w: %s", err, strings.TrimSpace(string(diff)))
	}
	combined := strings.TrimSpace(string(stat)) + "\n\n" + string(diff)
	if len(combined) <= maxReviewDiffBytes {
		return combined, false, nil
	}
	cut := maxReviewDiffBytes
	if cut > len(combined) {
		cut = len(combined)
	}
	return strings.ToValidUTF8(combined[:cut], "") + "\n\n[diff truncated at prompt limit; inspect checkout]\n", true, nil
}
