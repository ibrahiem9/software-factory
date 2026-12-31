package orchestrator_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

type fakeReviewProvider struct {
	snapshot gitprovider.PRSnapshot
	checks   []gitprovider.CheckRun
	reviews  []gitprovider.PRReview
	mergeErr error
	mergeRes gitprovider.MergePRResult
	merged   []gitprovider.MergePRRequest

	bp gitprovider.BranchProtection
	rp gitprovider.ReviewProtection
	ap gitprovider.AdminProtection
	fp gitprovider.ForcePushProtection
}

func (f *fakeReviewProvider) OpenPR(context.Context, gitprovider.OpenPRRequest) (gitprovider.PullRequest, error) {
	return gitprovider.PullRequest{}, nil
}
func (f *fakeReviewProvider) ReadPRSnapshot(context.Context, string, int) (gitprovider.PRSnapshot, error) {
	return f.snapshot, nil
}
func (f *fakeReviewProvider) ReadCheckRuns(context.Context, string, string) ([]gitprovider.CheckRun, error) {
	return f.checks, nil
}
func (f *fakeReviewProvider) ReadPRReviews(context.Context, string, int) ([]gitprovider.PRReview, error) {
	return f.reviews, nil
}
func (f *fakeReviewProvider) MergePR(_ context.Context, req gitprovider.MergePRRequest) (gitprovider.MergePRResult, error) {
	f.merged = append(f.merged, req)
	if f.mergeErr == nil && f.mergeRes.Merged {
		f.snapshot.Merged = true
		f.snapshot.State = "closed"
		f.snapshot.MergeCommitSHA = f.mergeRes.SHA
	}
	return f.mergeRes, f.mergeErr
}
func (f *fakeReviewProvider) ReadBranchProtection(context.Context, string, string) (gitprovider.BranchProtection, error) {
	return f.bp, nil
}
func (f *fakeReviewProvider) ReadReviewProtection(context.Context, string, string) (gitprovider.ReviewProtection, error) {
	return f.rp, nil
}
func (f *fakeReviewProvider) ReadAdminProtection(context.Context, string, string) (gitprovider.AdminProtection, error) {
	return f.ap, nil
}
func (f *fakeReviewProvider) ReadForcePushProtection(context.Context, string, string) (gitprovider.ForcePushProtection, error) {
	return f.fp, nil
}

func completeReviewFixture(t *testing.T, autoMerge bool) (*fakeStore, *fakeReviewProvider, uuid.UUID, uuid.UUID, orch.TaskReview) {
	t.Helper()
	fs := newFakeStore()
	taskID, jobID := uuid.New(), uuid.New()
	head, base, merged := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	rec := orch.TaskReview{
		ID: uuid.New(), TaskID: taskID, JobID: jobID,
		Repository: "org/repo", PullRequest: 96,
		HeadSHA: head, BaseSHA: base, BaseRef: "main",
		Decision: "approve", Risk: "low", Confidence: 0.95,
		Summary: "Looks good.", FindingsJSON: []byte(`[]`),
		ProviderReviewID:      sql.NullInt64{Int64: 55, Valid: true},
		ProviderReviewerID:    sql.NullInt64{Int64: 222, Valid: true},
		ProviderReviewerLogin: sql.NullString{String: "reviewer[bot]", Valid: true},
		ProviderReviewState:   sql.NullString{String: "APPROVED", Valid: true},
	}
	fs.reviews[reviewKey(taskID, jobID)] = rec
	now := testTime()
	prov := &fakeReviewProvider{
		snapshot: gitprovider.PRSnapshot{
			Repository: "org/repo", Number: 96, HeadSHA: head, BaseSHA: base, BaseRef: "main",
			State: "open", Mergeability: "mergeable", MergeCommitSHA: merged,
			AuthorID: 111, AuthorLogin: "author",
		},
		checks:   []gitprovider.CheckRun{{ID: 1, Name: "ci", HeadSHA: head, AppID: 15368, Status: "completed", Conclusion: "success", CompletedAt: &now}},
		reviews:  []gitprovider.PRReview{{ID: 55, UserID: 222, CommitSHA: head, State: "APPROVED", SubmittedAt: &now}},
		mergeRes: gitprovider.MergePRResult{SHA: merged, Merged: true, Message: "merged"},
		bp:       gitprovider.BranchProtection{Repository: "org/repo", BaseRef: "main", Strict: true, Checks: []gitprovider.ProtectedCheck{{Name: "ci", AppID: 15368}}},
		rp:       gitprovider.ReviewProtection{Repository: "org/repo", BaseRef: "main", RequiredApprovingReviewCount: 1, DismissStaleReviews: true, RequireLastPushApproval: true, BypassAllowances: &gitprovider.ReviewBypassAllowances{}},
		ap:       gitprovider.AdminProtection{Repository: "org/repo", BaseRef: "main", Enabled: true},
		fp:       gitprovider.ForcePushProtection{Repository: "org/repo", BaseRef: "main", Enabled: boolPtr(false)},
	}
	fs.rows = []orch.ReconcileRow{{
		TaskID: taskID, TaskStatus: "in_progress", JobID: jobID, JobStatus: "succeeded",
		ResultCode: worker.TaskReviewPassed, Attempt: 1,
		ReviewEnabled: true, AutoMerge: autoMerge, MinReviewConfidence: 0.8,
		RequiredChecks: "ci", AllowUnprotectedMerge: true,
	}}
	return fs, prov, taskID, jobID, rec
}

func boolPtr(v bool) *bool { return &v }

func testTime() time.Time {
	return time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
}

func TestReconcileCompletedRunEnqueuesReview(t *testing.T) {
	fs := newFakeStore()
	taskID := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: taskID, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded",
		ResultCode: worker.TaskCompleted, Attempt: 1, ReviewEnabled: true,
	}}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger()}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.reviewEnqueued) != 1 || fs.reviewEnqueued[0] != taskID {
		t.Fatalf("reviewEnqueued = %v, want [%s]", fs.reviewEnqueued, taskID)
	}
	if _, done := fs.completed[taskID]; done {
		t.Fatal("completed run should stay in_progress while review is pending")
	}
}

func TestReconcileReviewPassedWithoutAutoMergeCompletes(t *testing.T) {
	fs, _, taskID, _, _ := completeReviewFixture(t, false)
	rc := &orch.Reconciler{Store: fs, Log: discardLogger()}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fs.completed[taskID] != "completed" {
		t.Fatalf("task status = %q, want completed", fs.completed[taskID])
	}
	if len(fs.merged) != 0 {
		t.Fatal("auto_merge=false must not merge")
	}
}

func TestReconcileReviewPassedAutoMergeMergesExactSHA(t *testing.T) {
	fs, prov, taskID, _, rec := completeReviewFixture(t, true)
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(prov.merged) != 1 {
		t.Fatalf("MergePR calls = %d, want 1", len(prov.merged))
	}
	if prov.merged[0].SHA != rec.HeadSHA || prov.merged[0].Number != rec.PullRequest {
		t.Fatalf("merge request = %+v, want exact reviewed SHA %s", prov.merged[0], rec.HeadSHA)
	}
	if fs.completed[taskID] != "completed" || fs.merged[taskID] == "" {
		t.Fatalf("task completion=%q merged=%q", fs.completed[taskID], fs.merged[taskID])
	}
}

func TestReconcileReviewBlocksSelfReviewer(t *testing.T) {
	fs, prov, taskID, _, _ := completeReviewFixture(t, true)
	prov.snapshot.AuthorID = 222 // same as provider reviewer
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(prov.merged) != 0 {
		t.Fatal("merging the PR was attempted with a same-identity reviewer")
	}
	if fs.completed[taskID] != "blocked" {
		t.Fatalf("task status = %q, want blocked", fs.completed[taskID])
	}
}

func TestReconcileReviewBlocksMissingRequiredCheck(t *testing.T) {
	fs, prov, taskID, _, _ := completeReviewFixture(t, true)
	fs.rows[0].RequiredChecks = "ci;lint"
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(prov.merged) != 0 || fs.completed[taskID] != "blocked" {
		t.Fatalf("missing required check did not block merge: merged=%d status=%q", len(prov.merged), fs.completed[taskID])
	}
}

func TestReconcileReviewWaitsForPendingChecks(t *testing.T) {
	fs, prov, taskID, _, _ := completeReviewFixture(t, true)
	prov.checks[0].Status = "in_progress"
	prov.checks[0].Conclusion = ""
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(prov.merged) != 0 {
		t.Fatal("merge was attempted while required checks were still running")
	}
	if _, done := fs.completed[taskID]; done {
		t.Fatalf("task should remain in_progress while checks are pending, got %q", fs.completed[taskID])
	}
}

func TestReconcileReviewBlocksWithoutBranchProtectionOverride(t *testing.T) {
	fs, prov, taskID, _, _ := completeReviewFixture(t, true)
	fs.rows[0].AllowUnprotectedMerge = false
	prov.bp.Strict = false
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(prov.merged) != 0 || fs.completed[taskID] != "blocked" {
		t.Fatalf("missing branch protection did not block merge: merged=%d status=%q", len(prov.merged), fs.completed[taskID])
	}
}

func TestReconcileReviewChangesRequestedEnqueuesFix(t *testing.T) {
	fs := newFakeStore()
	taskID := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: taskID, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "failed",
		ResultCode: worker.TaskReviewChangesRequested, Attempt: 1,
		ReviewEnabled: true, ReviewRounds: 1,
	}}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger()}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.reviewFixEnqueued) != 1 || fs.reviewFixEnqueued[0] != taskID {
		t.Fatalf("reviewFixEnqueued = %v, want [%s]", fs.reviewFixEnqueued, taskID)
	}
}

func TestReconcileReviewHumanReviewBlocksAndNotifies(t *testing.T) {
	fs := newFakeStore()
	taskID := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: taskID, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "failed",
		ResultCode: worker.TaskReviewHumanReview, Attempt: 1, ReviewEnabled: true,
	}}
	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fs.completed[taskID] != "blocked" {
		t.Fatalf("task status = %q, want blocked", fs.completed[taskID])
	}
	msg := notifyFor(notifier, taskID)
	if msg == nil || !msg.Approval {
		t.Fatalf("expected human-review approval notification, got %+v", msg)
	}
}
