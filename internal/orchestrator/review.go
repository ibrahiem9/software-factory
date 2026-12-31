package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/approvalchannel"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/review"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

const defaultMinReviewConfidence = 0.8
const maxMergeCheckWait = 20 * time.Minute

func formatReviewFeedback(summary string, findingsJSON []byte) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(summary))
	var findings []review.Finding
	if json.Unmarshal(findingsJSON, &findings) == nil && len(findings) > 0 {
		b.WriteString("\n\nFindings:")
		for i, f := range findings {
			loc := f.Path
			if f.Line != nil {
				loc = fmt.Sprintf("%s:%d", loc, *f.Line)
			}
			fmt.Fprintf(&b, "\n%d. [%s] %s — %s (evidence: %s)", i+1, f.Severity, loc, strings.TrimSpace(f.Body), strings.TrimSpace(f.Evidence))
		}
	}
	return b.String()
}

func (rc *Reconciler) handleReviewGate(ctx context.Context, row ReconcileRow) (bool, error) {
	switch row.ResultCode {
	case worker.TaskCompleted:
		if !row.ReviewEnabled {
			return false, nil
		}
		jobID, enqueued, err := rc.Store.EnqueueReviewJob(ctx, row.TaskID, row.JobID)
		if err != nil {
			return false, err
		}
		if enqueued {
			rc.audit(ctx, row.TaskID, "review_enqueued", map[string]any{
				"review_job_id": jobID.String(), "parent_job_id": row.JobID.String(), "round": row.ReviewRounds + 1,
			})
			return true, nil
		}
		if row.ReviewRounds >= 2 {
			return true, rc.escalateReview(ctx, row, "review budget exhausted before a passing verdict")
		}
		// A concurrent reconcile or an already-enqueued review job owns the next
		// transition; leave the task in_progress without a duplicate side effect.
		return true, nil

	case worker.TaskReviewPassed:
		return true, rc.finishReviewPassed(ctx, row)
	case worker.TaskReviewChangesRequested:
		return true, rc.handleReviewChangesRequested(ctx, row)
	case worker.TaskReviewHumanReview:
		return true, rc.escalateReview(ctx, row, "reviewer verdict requires human review")
	case worker.TaskReviewFailed:
		return true, rc.escalateReview(ctx, row, "reviewer job failed or could not produce a valid verdict")
	default:
		return false, nil
	}
}

func (rc *Reconciler) handleReviewChangesRequested(ctx context.Context, row ReconcileRow) error {
	jobID, enqueued, err := rc.Store.EnqueueReviewFixJob(ctx, row.TaskID, row.JobID)
	if err != nil {
		return err
	}
	if enqueued {
		rc.audit(ctx, row.TaskID, "review_fix_enqueued", map[string]any{
			"fix_job_id": jobID.String(), "review_job_id": row.JobID.String(), "correction_round": row.CorrectionRounds + 1,
		})
		return nil
	}
	return rc.escalateReview(ctx, row, "review requested changes with no correction/review budget remaining")
}

func (rc *Reconciler) finishReviewPassed(ctx context.Context, row ReconcileRow) error {
	rec, ok, err := rc.Store.ReadTaskReview(ctx, row.TaskID, row.JobID)
	if err != nil {
		return err
	}
	if !ok {
		return rc.escalateReview(ctx, row, "review_passed result has no durable review record")
	}
	if !row.AutoMerge {
		if err := rc.Store.CompleteTask(ctx, row.TaskID, "completed"); err != nil {
			return err
		}
		rc.audit(ctx, row.TaskID, "review_passed_pr_left_open", map[string]any{
			"job_id": row.JobID.String(), "pr_number": rec.PullRequest, "head_sha": rec.HeadSHA,
		})
		rc.notifyCustom(ctx, row.TaskID.String(), fmt.Sprintf("✅ Task %s review passed — PR #%d left open for human merge.", row.TaskID, rec.PullRequest), false, "")
		rc.Metrics.Transition("completed")
		return nil
	}

	mergedSHA, reasons, pending, err := rc.attemptReviewMerge(ctx, row, rec)
	if err != nil {
		return err
	}
	if pending {
		// Required provider checks are still running. Leave the task in_progress;
		// the next reconcile pass will re-evaluate the same exact head.
		return nil
	}
	if len(reasons) > 0 {
		if err := rc.Store.CompleteTask(ctx, row.TaskID, "blocked"); err != nil {
			return err
		}
		rc.audit(ctx, row.TaskID, "review_merge_blocked", map[string]any{
			"job_id": row.JobID.String(), "pr_number": rec.PullRequest,
			"reviewed_head_sha": rec.HeadSHA, "reasons": reasons,
		})
		rc.notifyReviewEscalation(ctx, row.TaskID.String(), "merge gate blocked: "+strings.Join(reasons, "; "), rec.Summary)
		rc.Metrics.Transition("blocked")
		return nil
	}
	if err := rc.Store.CompleteMergedTask(ctx, row.TaskID, mergedSHA); err != nil {
		if errors.Is(err, ErrMergeConflict) {
			rc.audit(ctx, row.TaskID, "review_merged_conflict", map[string]any{"merged_sha": mergedSHA})
			return nil
		}
		return err
	}
	rc.audit(ctx, row.TaskID, "review_merged", map[string]any{
		"job_id": row.JobID.String(), "pr_number": rec.PullRequest,
		"reviewed_head_sha": rec.HeadSHA, "merged_sha": mergedSHA,
		"provider_review_id": rec.ProviderReviewID.Int64, "provider_reviewer_id": rec.ProviderReviewerID.Int64,
		"allow_unprotected_merge": row.AllowUnprotectedMerge,
	})
	rc.notifyCustom(ctx, row.TaskID.String(), fmt.Sprintf("✅ Task %s merged PR #%d at %s.", row.TaskID, rec.PullRequest, mergedSHA), false, "")
	rc.Metrics.Transition("completed")
	return nil
}

func (rc *Reconciler) escalateReview(ctx context.Context, row ReconcileRow, reason string) error {
	rec, ok, err := rc.Store.ReadTaskReview(ctx, row.TaskID, row.JobID)
	if err != nil {
		return err
	}
	if err := rc.Store.CompleteTask(ctx, row.TaskID, "blocked"); err != nil {
		return err
	}
	payload := map[string]any{"job_id": row.JobID.String(), "reason": reason}
	summary := ""
	if ok {
		payload["decision"] = rec.Decision
		payload["risk"] = rec.Risk
		payload["confidence"] = rec.Confidence
		payload["pr_number"] = rec.PullRequest
		payload["reviewed_head_sha"] = rec.HeadSHA
		summary = rec.Summary
	}
	rc.audit(ctx, row.TaskID, "review_escalated", payload)
	rc.notifyReviewEscalation(ctx, row.TaskID.String(), reason, summary)
	rc.Metrics.Transition("blocked")
	return nil
}

// attemptReviewMerge rechecks every deterministic gate against the live
// provider immediately before merging. Reasons are blocking policy failures;
// errors are transient/safety failures that leave the task in_progress so the
// next reconcile pass can retry safely.
func (rc *Reconciler) attemptReviewMerge(ctx context.Context, row ReconcileRow, rec TaskReview) (string, []string, bool, error) {
	reasons := []string{}
	minConfidence := row.MinReviewConfidence
	if minConfidence <= 0 || minConfidence > 1 {
		minConfidence = defaultMinReviewConfidence
	}
	if rec.Decision != "approve" || rec.Risk != "low" || rec.Confidence < minConfidence {
		reasons = append(reasons, "reviewer verdict is not a low-risk approval meeting the confidence floor")
	}
	if !rec.ProviderReviewID.Valid || rec.ProviderReviewID.Int64 <= 0 {
		reasons = append(reasons, "no provider review was submitted")
	}
	if !rec.ProviderReviewerID.Valid || rec.ProviderReviewerID.Int64 <= 0 {
		reasons = append(reasons, "provider reviewer identity is missing")
	}
	if rec.ProviderReviewState.String != "APPROVED" {
		reasons = append(reasons, "provider review state is not APPROVED")
	}
	var findings []review.Finding
	if err := json.Unmarshal(rec.FindingsJSON, &findings); err != nil || findings == nil {
		reasons = append(reasons, "durable review findings are missing or invalid")
	} else {
		for _, f := range findings {
			if f.Severity == "high" || f.Severity == "critical" || (f.Security != nil && *f.Security) {
				reasons = append(reasons, "review contains a high/critical or security finding")
				break
			}
		}
	}
	if len(reasons) > 0 {
		return "", reasons, false, nil
	}

	if err := checkSafety(ctx); err != nil {
		return "", nil, false, err
	}
	provider := rc.Provider
	if provider == nil {
		return "", []string{"no git provider is configured for merge"}, false, nil
	}
	snapReader, ok := provider.(gitprovider.PRSnapshotReader)
	checkReader, okChecks := provider.(gitprovider.CheckRunReader)
	reviewReader, okReviews := provider.(gitprovider.PRReviewReader)
	merger, okMerge := provider.(gitprovider.PRMerger)
	if !ok || !okChecks || !okReviews || !okMerge {
		return "", []string{"git provider does not implement snapshot/check/review/merge capabilities"}, false, nil
	}

	snapshot, err := snapReader.ReadPRSnapshot(ctx, rec.Repository, rec.PullRequest)
	if err != nil {
		return "", nil, false, fmt.Errorf("review merge: read PR snapshot: %w", err)
	}
	if snapshot.HeadSHA != rec.HeadSHA || snapshot.BaseSHA != rec.BaseSHA || snapshot.BaseRef != rec.BaseRef {
		return "", []string{"PR head, base commit or base branch changed since review"}, false, nil
	}
	if snapshot.Number != rec.PullRequest || snapshot.Repository != rec.Repository {
		return "", []string{"provider returned a different PR identity"}, false, nil
	}
	if snapshot.Merged {
		if snapshot.MergeCommitSHA == "" {
			return "", []string{"PR is already merged but no merge commit SHA is visible"}, false, nil
		}
		return snapshot.MergeCommitSHA, nil, false, nil
	}
	if snapshot.State == "open" && !snapshot.Draft && snapshot.Mergeability == "unknown" {
		// GitHub computes mergeability asynchronously after a push/PR creation.
		// Leave the task in_progress so the next reconcile pass can retry.
		return "", nil, false, errors.New("provider mergeability is not yet computed")
	}
	if snapshot.State != "open" || snapshot.Draft || snapshot.Mergeability != "mergeable" {
		return "", []string{"PR is not open, non-draft and mergeable"}, false, nil
	}
	if snapshot.AuthorID <= 0 {
		return "", []string{"PR author identity is unavailable; reviewer independence cannot be proven"}, false, nil
	}
	if snapshot.AuthorID == rec.ProviderReviewerID.Int64 {
		return "", []string{"provider reviewer identity equals the PR author; independent approval required"}, false, nil
	}

	runs, err := checkReader.ReadCheckRuns(ctx, rec.Repository, snapshot.HeadSHA)
	if err != nil {
		return "", nil, false, fmt.Errorf("review merge: read check runs: %w", err)
	}
	checkReasons, checksPending := evaluateCheckRuns(row.RequiredChecks, snapshot.HeadSHA, runs)
	if len(checkReasons) > 0 {
		return "", checkReasons, false, nil
	}
	if checksPending {
		if !rec.CreatedAt.IsZero() && time.Since(rec.CreatedAt.UTC()) > maxMergeCheckWait {
			return "", []string{"required checks did not complete within the merge-check timeout"}, false, nil
		}
		return "", nil, true, nil
	}

	reviews, err := reviewReader.ReadPRReviews(ctx, rec.Repository, rec.PullRequest)
	if err != nil {
		return "", nil, false, fmt.Errorf("review merge: read PR reviews: %w", err)
	}
	reasons = append(reasons, evaluateProviderReviews(rec, snapshot, reviews)...)

	if !row.AllowUnprotectedMerge {
		protectionReasons, err := reviewBranchProtection(ctx, provider, row.RequiredChecks, snapshot)
		if err != nil {
			return "", nil, false, fmt.Errorf("review merge: read branch protection: %w", err)
		}
		reasons = append(reasons, protectionReasons...)
	}
	if len(reasons) > 0 {
		return "", reasons, false, nil
	}
	if err := checkSafety(ctx); err != nil {
		return "", nil, false, err
	}
	res, err := merger.MergePR(ctx, gitprovider.MergePRRequest{
		Repository: rec.Repository,
		Number:     rec.PullRequest,
		SHA:        snapshot.HeadSHA,
		Method:     "merge",
	})
	if err != nil {
		if errors.Is(err, gitprovider.ErrHeadMoved) || errors.Is(err, gitprovider.ErrPRNotMergeable) {
			return "", []string{err.Error()}, false, nil
		}
		return "", nil, false, fmt.Errorf("review merge: merge PR: %w", err)
	}
	if !res.Merged || res.SHA == "" {
		return "", []string{"provider did not confirm the merge"}, false, nil
	}
	// Verify the merge result where possible; a read failure after a confirmed
	// merge must not lose the successful merge result.
	if after, readErr := snapReader.ReadPRSnapshot(ctx, rec.Repository, rec.PullRequest); readErr == nil {
		if !after.Merged || (after.MergeCommitSHA != "" && after.MergeCommitSHA != res.SHA) {
			return "", []string{"provider merge result did not match the stored merge commit"}, false, nil
		}
	}
	return res.SHA, nil, false, nil
}

func parseRequiredChecks(raw string) ([]string, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == ',' || r == '\n' || r == '\r' })
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate required check %q", name)
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

func evaluateCheckRuns(requiredRaw, headSHA string, runs []gitprovider.CheckRun) ([]string, bool) {
	reasons := []string{}
	required, err := parseRequiredChecks(requiredRaw)
	if err != nil {
		return []string{err.Error()}, false
	}
	inProgress := false
	successful := 0
	for _, run := range runs {
		if run.HeadSHA != headSHA {
			reasons = append(reasons, fmt.Sprintf("check %q is bound to a different commit", run.Name))
			continue
		}
		if run.Status != "completed" {
			inProgress = true
			continue
		}
		switch run.Conclusion {
		case "success":
			successful++
		case "neutral", "skipped":
		default:
			reasons = append(reasons, fmt.Sprintf("check %q concluded %s", run.Name, run.Conclusion))
		}
	}
	if len(required) == 0 {
		if len(reasons) > 0 {
			return reasons, false
		}
		if successful == 0 {
			if inProgress || len(runs) == 0 {
				return reasons, true
			}
			reasons = append(reasons, "no successful provider check run exists for the reviewed commit")
		}
		return reasons, false
	}
	missing := []string{}
	for _, name := range required {
		matches := []gitprovider.CheckRun{}
		for _, run := range runs {
			if run.Name == name {
				matches = append(matches, run)
			}
		}
		if len(matches) == 0 {
			missing = append(missing, name)
			continue
		}
		if len(matches) != 1 {
			reasons = append(reasons, fmt.Sprintf("required check %q is duplicated at the reviewed commit", name))
			continue
		}
		run := matches[0]
		if run.HeadSHA != headSHA {
			reasons = append(reasons, fmt.Sprintf("required check %q is bound to a different commit", name))
			continue
		}
		if run.Status != "completed" {
			inProgress = true
			continue
		}
		if run.Conclusion != "success" {
			reasons = append(reasons, fmt.Sprintf("required check %q concluded %s at the reviewed commit", name, run.Conclusion))
		}
	}
	if len(missing) > 0 {
		if len(reasons) > 0 {
			return reasons, false
		}
		if inProgress || len(runs) == 0 {
			return nil, true
		}
		for _, name := range missing {
			reasons = append(reasons, fmt.Sprintf("required check %q is missing at the reviewed commit", name))
		}
		return reasons, false
	}
	if len(reasons) > 0 {
		return reasons, false
	}
	return nil, inProgress
}

func evaluateProviderReviews(rec TaskReview, snapshot gitprovider.PRSnapshot, reviews []gitprovider.PRReview) []string {
	reasons := []string{}
	if !rec.ProviderReviewID.Valid || !rec.ProviderReviewerID.Valid {
		return []string{"provider review identity is missing"}
	}
	var recorded *gitprovider.PRReview
	for i := range reviews {
		r := reviews[i]
		if r.ID == rec.ProviderReviewID.Int64 {
			recorded = &reviews[i]
		}
	}
	if recorded == nil {
		return []string{"provider approval review is not present in review history"}
	}
	if recorded.UserID != rec.ProviderReviewerID.Int64 || recorded.UserID == snapshot.AuthorID {
		reasons = append(reasons, "provider approval is from the wrong reviewer or the PR author")
	}
	if recorded.CommitSHA != snapshot.HeadSHA || recorded.State != "APPROVED" || recorded.SubmittedAt == nil || recorded.SubmittedAt.IsZero() {
		reasons = append(reasons, "provider approval is missing, stale, for another commit or not APPROVED")
	}
	// Reject a later conflicting review by the same account on the same commit.
	for _, r := range reviews {
		if r.UserID != rec.ProviderReviewerID.Int64 || r.CommitSHA != snapshot.HeadSHA {
			continue
		}
		if r.ID == rec.ProviderReviewID.Int64 {
			continue
		}
		if r.SubmittedAt != nil && recorded.SubmittedAt != nil && !r.SubmittedAt.Before(*recorded.SubmittedAt) {
			reasons = append(reasons, "a later provider review by the same reviewer supersedes the approval")
		}
	}
	return reasons
}

func reviewBranchProtection(ctx context.Context, provider gitprovider.Provider, requiredRaw string, snapshot gitprovider.PRSnapshot) ([]string, error) {
	reasons := []string{}
	bpReader, okBP := provider.(gitprovider.BranchProtectionReader)
	rpReader, okRP := provider.(gitprovider.ReviewProtectionReader)
	apReader, okAP := provider.(gitprovider.AdminProtectionReader)
	fpReader, okFP := provider.(gitprovider.ForcePushProtectionReader)
	if !okBP || !okRP || !okAP || !okFP {
		return []string{"branch protection readers are unavailable"}, nil
	}
	bp, err := bpReader.ReadBranchProtection(ctx, snapshot.Repository, snapshot.BaseRef)
	if err != nil {
		return nil, err
	}
	required, err := parseRequiredChecks(requiredRaw)
	if err != nil {
		reasons = append(reasons, err.Error())
	} else if !bp.Strict || bp.Repository != snapshot.Repository || bp.BaseRef != snapshot.BaseRef || len(bp.Checks) == 0 {
		reasons = append(reasons, "base branch lacks strict classic required-check protection")
	} else {
		configured := map[string]bool{}
		for _, check := range bp.Checks {
			if check.AppID <= 0 || configured[check.Name] {
				reasons = append(reasons, "base branch protection contains an invalid or duplicate check")
				break
			}
			configured[check.Name] = true
		}
		for _, name := range required {
			if !configured[name] {
				reasons = append(reasons, fmt.Sprintf("configured required check %q is not enforced by branch protection", name))
			}
		}
	}
	rp, err := rpReader.ReadReviewProtection(ctx, snapshot.Repository, snapshot.BaseRef)
	if err != nil {
		return nil, err
	}
	if rp.Repository != snapshot.Repository || rp.BaseRef != snapshot.BaseRef || !rp.DismissStaleReviews || !rp.RequireLastPushApproval || rp.RequiredApprovingReviewCount < 1 || rp.RequireCodeOwnerReviews || rp.BypassAllowances == nil || rp.BypassAllowances.Users != 0 || rp.BypassAllowances.Teams != 0 || rp.BypassAllowances.Apps != 0 {
		reasons = append(reasons, "base branch lacks strict required-review protection with empty bypass allowances")
	}
	ap, err := apReader.ReadAdminProtection(ctx, snapshot.Repository, snapshot.BaseRef)
	if err != nil {
		return nil, err
	}
	if ap.Repository != snapshot.Repository || ap.BaseRef != snapshot.BaseRef || !ap.Enabled {
		reasons = append(reasons, "base branch does not enforce classic protection for administrators")
	}
	fp, err := fpReader.ReadForcePushProtection(ctx, snapshot.Repository, snapshot.BaseRef)
	if err != nil {
		return nil, err
	}
	if fp.Repository != snapshot.Repository || fp.BaseRef != snapshot.BaseRef || fp.Enabled == nil || *fp.Enabled {
		reasons = append(reasons, "base branch does not explicitly disable classic force pushes")
	}
	return reasons, nil
}

func (rc *Reconciler) notifyReviewEscalation(ctx context.Context, taskID, reason, summary string) {
	text := "⛔ Task " + taskID + " needs human review: " + reason
	if strings.TrimSpace(summary) != "" {
		trimmed := strings.TrimSpace(summary)
		if len(trimmed) > 800 {
			trimmed = trimmed[:800] + "…"
		}
		text += "\n\nReviewer summary: " + trimmed
	}
	rc.notifyCustom(ctx, taskID, text, true, "")
}

func (rc *Reconciler) notifyCustom(ctx context.Context, taskID, text string, approval bool, kind string) {
	if rc.Notify == nil {
		return
	}
	if err := rc.Notify.Post(ctx, approvalchannel.Message{
		Text: text, TaskID: taskID, Approval: approval, Kind: kind,
	}); err != nil {
		if rc.Log != nil {
			rc.Log.Warn("approval-channel notify failed", "task_id", taskID, "err", err)
		}
	}
}
