package orchestrator_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/approvalchannel"
	"github.com/ibrahiem9/software-factory/internal/gitprovider"
	orch "github.com/ibrahiem9/software-factory/internal/orchestrator"
	"github.com/ibrahiem9/software-factory/internal/worker"
)

type fakeJobObserver struct {
	states map[uuid.UUID]orch.ObservedJobState
	err    error
	calls  []uuid.UUID
}

func (f *fakeJobObserver) Observe(_ context.Context, _ string, jobID uuid.UUID) (orch.ObservedJobState, error) {
	f.calls = append(f.calls, jobID)
	if f.err != nil {
		return orch.ObservedJobActive, f.err
	}
	return f.states[jobID], nil
}

// captureNotifier records every approvalchannel.Message posted, for the
// reconcile-notification test.
type captureNotifier struct {
	mu   sync.Mutex
	msgs []approvalchannel.Message
}

func (c *captureNotifier) Post(_ context.Context, m approvalchannel.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, m)
	return nil
}

func TestReconcileOnce_MapsJobOutcomesToTasks(t *testing.T) {
	fs := newFakeStore()

	completedT := uuid.New()
	blockedT := uuid.New()
	haltedT := uuid.New()
	rateT := uuid.New()
	infra1T := uuid.New() // attempt 1 — dispatcher still owns it
	infra2T := uuid.New() // attempt 2 — exhausted → blocked
	startingT := uuid.New()
	runningT := uuid.New()

	row := func(task uuid.UUID, taskStatus, jobStatus, code string, attempt int) orch.ReconcileRow {
		return orch.ReconcileRow{TaskID: task, TaskStatus: taskStatus, JobID: uuid.New(), JobStatus: jobStatus, ResultCode: code, Attempt: attempt}
	}
	fs.rows = []orch.ReconcileRow{
		row(completedT, "in_progress", "succeeded", "completed", 1),
		row(blockedT, "in_progress", "failed", "blocked", 1),
		row(haltedT, "in_progress", "failed", "halted", 1),
		row(rateT, "in_progress", "failed", "rate_limited", 1),
		row(infra1T, "in_progress", "failed", "infra_error", 1),
		row(infra2T, "in_progress", "failed", "infra_error", 2),
		row(startingT, "queued", "running", "", 1),
		row(runningT, "in_progress", "running", "", 1),
	}

	rc := &orch.Reconciler{Store: fs, Log: discardLogger()}
	n, err := rc.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	wantCompleted := map[uuid.UUID]string{
		completedT: "completed",
		blockedT:   "blocked",
		haltedT:    "halted_budget",
		rateT:      "blocked",
		infra2T:    "blocked",
	}
	for task, want := range wantCompleted {
		if got := fs.completed[task]; got != want {
			t.Errorf("task %v terminal status = %q, want %q", task, got, want)
		}
	}
	if _, ok := fs.completed[infra1T]; ok {
		t.Errorf("infra_error attempt 1 should not terminate the task (dispatcher retry pending)")
	}
	if !fs.inProgress[startingT] {
		t.Errorf("queued task with a running job should be marked in_progress")
	}
	if fs.inProgress[runningT] {
		t.Errorf("already in_progress task should not be re-marked")
	}

	// transitions: 5 terminal + 1 in_progress promotion = 6.
	if n != 6 {
		t.Errorf("transitions = %d, want 6", n)
	}
}

func TestReconcileOnce_NotifiesOnTerminalTransitions(t *testing.T) {
	fs := newFakeStore()
	completedT := uuid.New()
	blockedT := uuid.New()
	haltedT := uuid.New()
	queuedT := uuid.New() // promotion only — no notification

	row := func(task uuid.UUID, taskStatus, jobStatus, code string) orch.ReconcileRow {
		return orch.ReconcileRow{TaskID: task, TaskStatus: taskStatus, JobID: uuid.New(), JobStatus: jobStatus, ResultCode: code, Attempt: 1}
	}
	fs.rows = []orch.ReconcileRow{
		row(completedT, "in_progress", "succeeded", "completed"),
		row(blockedT, "in_progress", "failed", "blocked"),
		row(haltedT, "in_progress", "failed", "halted"),
		row(queuedT, "queued", "running", ""),
	}

	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	// One notification per terminal transition (not the in_progress promotion).
	byTask := map[string]approvalchannel.Message{}
	for _, m := range notifier.msgs {
		byTask[m.TaskID] = m
	}
	if len(byTask) != 3 {
		t.Fatalf("notifications = %d, want 3 (completed/blocked/halted): %+v", len(byTask), notifier.msgs)
	}
	if m := byTask[completedT.String()]; m.Approval {
		t.Error("completed notification should not be an approval request")
	}
	if m := byTask[blockedT.String()]; !m.Approval {
		t.Error("blocked notification should be an approval request")
	}
	if m := byTask[haltedT.String()]; !m.Approval {
		t.Error("halted notification should be an approval request")
	}
	if _, ok := byTask[queuedT.String()]; ok {
		t.Error("in_progress promotion should not notify")
	}
}

func TestReconcileOnce_ObservesFailedWorkerJob(t *testing.T) {
	fs := newFakeStore()
	taskID := uuid.New()
	jobID := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: taskID, TaskStatus: "in_progress", JobID: jobID,
		JobStatus: "running", ResultCode: "", Attempt: 2, Namespace: "factory-test",
	}}
	observer := &fakeJobObserver{states: map[uuid.UUID]orch.ObservedJobState{
		jobID: orch.ObservedJobFailed,
	}}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), JobObserver: observer}
	n, err := rc.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if len(observer.calls) != 1 || observer.calls[0] != jobID {
		t.Fatalf("observer calls = %v, want [%s]", observer.calls, jobID)
	}
	if len(fs.observedJobIDs) != 1 || fs.observedJobIDs[0] != jobID {
		t.Fatalf("MarkJobFailed calls = %v, want [%s]", fs.observedJobIDs, jobID)
	}
	if got := fs.completed[taskID]; got != "blocked" {
		t.Errorf("task status = %q, want blocked after observed infra_error on final attempt", got)
	}
	if n != 1 {
		t.Errorf("transitions = %d, want 1", n)
	}
}

func TestReconcileOnce_JobObserverErrorLeavesJobRunning(t *testing.T) {
	fs := newFakeStore()
	taskID := uuid.New()
	jobID := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: taskID, TaskStatus: "in_progress", JobID: jobID,
		JobStatus: "running", ResultCode: "", Attempt: 1, Namespace: "factory-test",
	}}
	observer := &fakeJobObserver{err: errors.New("forbidden")}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), JobObserver: observer}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if len(fs.observedJobIDs) != 0 {
		t.Fatalf("MarkJobFailed calls = %v, want none on observer error", fs.observedJobIDs)
	}
	if _, ok := fs.completed[taskID]; ok {
		t.Fatalf("observer error should not complete task, got %q", fs.completed[taskID])
	}
}

// B5 PR gate: a job that finished awaiting_approval maps the task to
// waiting_on_approval and posts a PR-gate approval notification (Kind=pr_gate),
// so the TUI shows Approve/Reject rather than Resume/Defer/Cancel.
func TestReconcileOnce_AwaitingApprovalMapsAndNotifies(t *testing.T) {
	fs := newFakeStore()
	gateT := uuid.New()
	fs.rows = []orch.ReconcileRow{
		{TaskID: gateT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded", ResultCode: "awaiting_approval", Attempt: 1},
	}

	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	if got := fs.completed[gateT]; got != "waiting_on_approval" {
		t.Errorf("task status = %q, want waiting_on_approval", got)
	}
	var msg *approvalchannel.Message
	for i := range notifier.msgs {
		if notifier.msgs[i].TaskID == gateT.String() {
			msg = &notifier.msgs[i]
		}
	}
	if msg == nil {
		t.Fatal("no notification for the gated task")
	}
	if !msg.Approval {
		t.Error("PR-gate notification should be an approval request")
	}
	if msg.Kind != approvalchannel.KindPRGate {
		t.Errorf("notification Kind = %q, want %q", msg.Kind, approvalchannel.KindPRGate)
	}
}

// H2 verify gate — Tier 1: an agent job that finished awaiting_verification on a
// verify_gated project parks the task at awaiting_verification and posts a
// verify_gate approval (Verify/Skip), without enqueuing a verify job yet.
func TestReconcileOnce_VerifyGatedParksAndNotifies(t *testing.T) {
	fs := newFakeStore()
	gateT := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: gateT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded",
		ResultCode: "awaiting_verification", Attempt: 1,
		VerifyGated: sql.NullBool{Bool: true, Valid: true},
	}}

	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	if got := fs.completed[gateT]; got != "awaiting_verification" {
		t.Errorf("task status = %q, want awaiting_verification", got)
	}
	if len(fs.verifyEnqueued) != 0 {
		t.Errorf("gated task should NOT auto-enqueue a verify job; got %v", fs.verifyEnqueued)
	}
	msg := notifyFor(notifier, gateT)
	if msg == nil || !msg.Approval || msg.Kind != approvalchannel.KindVerifyGate {
		t.Errorf("want a verify_gate approval notification, got %+v", msg)
	}
}

// H2 verify gate — Tier 2: an ungated (verify_gated NULL/false) awaiting_verification
// auto-enqueues the verify job and leaves the task in_progress (no park, no notify).
func TestReconcileOnce_VerifyUngatedAutoEnqueues(t *testing.T) {
	fs := newFakeStore()
	autoT := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: autoT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded",
		ResultCode: "awaiting_verification", Attempt: 1,
		// VerifyGated NULL → Tier 2 auto.
	}}

	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	if len(fs.verifyEnqueued) != 1 || fs.verifyEnqueued[0] != autoT {
		t.Fatalf("verifyEnqueued = %v, want [%s]", fs.verifyEnqueued, autoT)
	}
	if _, parked := fs.completed[autoT]; parked {
		t.Errorf("Tier-2 auto should keep the task in_progress, not park it (completed=%v)", fs.completed[autoT])
	}
	if notifyFor(notifier, autoT) != nil {
		t.Error("Tier-2 auto-enqueue should not notify")
	}
}

// H2 verify gate: a verify job that passed, on a project with no PR-approval gate,
// opens the held PR (from pending_pr) and completes the task.
func TestReconcileOnce_VerifyPassedOpensPR(t *testing.T) {
	fs := newFakeStore()
	passT := uuid.New()
	fs.readPendingPR[passT] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/9-x", Base: "main"}
	fs.rows = []orch.ReconcileRow{{
		TaskID: passT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded",
		ResultCode: "verify_passed", Attempt: 1,
	}}

	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 7, URL: "http://git/pr/7"}}
	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier, Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	if prov.calls != 1 {
		t.Errorf("OpenPR calls = %d, want 1", prov.calls)
	}
	if len(fs.verifyCompleted) != 1 || fs.verifyCompleted[0] != passT {
		t.Errorf("verifyCompleted = %v, want [%s]", fs.verifyCompleted, passT)
	}
	if msg := notifyFor(notifier, passT); msg == nil || msg.Approval {
		t.Errorf("want a plain completed notification, got %+v", msg)
	}
}

// H2 verify gate: a verify_passed on a project that ALSO requires PR approval
// chains to the B5 gate — park at waiting_on_approval, notify pr_gate, open no PR.
func TestReconcileOnce_VerifyPassedChainsToApproval(t *testing.T) {
	fs := newFakeStore()
	chainT := uuid.New()
	fs.readPendingPR[chainT] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/9-x", Base: "main"}
	fs.rows = []orch.ReconcileRow{{
		TaskID: chainT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded",
		ResultCode: "verify_passed", Attempt: 1,
		RequirePRApproval: sql.NullBool{Bool: true, Valid: true},
	}}

	prov := &fakeProvider{}
	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier, Provider: prov}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	if prov.calls != 0 {
		t.Errorf("OpenPR calls = %d, want 0 (PR is held for approval)", prov.calls)
	}
	if got := fs.completed[chainT]; got != "waiting_on_approval" {
		t.Errorf("task status = %q, want waiting_on_approval", got)
	}
	if msg := notifyFor(notifier, chainT); msg == nil || msg.Kind != approvalchannel.KindPRGate {
		t.Errorf("want a pr_gate approval notification, got %+v", msg)
	}
}

// H2 verify gate: the global require-approval default applies when the project
// sets no override (RequirePRApproval NULL) — verify_passed then chains to approval.
func TestReconcileOnce_VerifyPassedHonorsGlobalApprovalDefault(t *testing.T) {
	fs := newFakeStore()
	gT := uuid.New()
	fs.readPendingPR[gT] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/9-x", Base: "main"}
	fs.rows = []orch.ReconcileRow{{
		TaskID: gT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "succeeded",
		ResultCode: "verify_passed", Attempt: 1, // RequirePRApproval NULL → use global
	}}

	prov := &fakeProvider{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Provider: prov, GlobalRequirePRApproval: true}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if prov.calls != 0 {
		t.Errorf("OpenPR calls = %d, want 0 (global approval default holds the PR)", prov.calls)
	}
	if got := fs.completed[gT]; got != "waiting_on_approval" {
		t.Errorf("task status = %q, want waiting_on_approval", got)
	}
}

// H2 verify gate: a verify job that ran and failed blocks the task for triage.
func TestReconcileOnce_VerifyFailedBlocks(t *testing.T) {
	fs := newFakeStore()
	failT := uuid.New()
	fs.rows = []orch.ReconcileRow{{
		TaskID: failT, TaskStatus: "in_progress", JobID: uuid.New(), JobStatus: "failed",
		ResultCode: "verify_failed", Attempt: 1,
	}}

	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if got := fs.completed[failT]; got != "blocked" {
		t.Errorf("task status = %q, want blocked", got)
	}
	if msg := notifyFor(notifier, failT); msg == nil || !msg.Approval {
		t.Errorf("want a blocked approval notification, got %+v", msg)
	}
}

// notifyFor returns the (last) notification posted for a task id, or nil.
func notifyFor(c *captureNotifier, taskID uuid.UUID) *approvalchannel.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out *approvalchannel.Message
	for i := range c.msgs {
		if c.msgs[i].TaskID == taskID.String() {
			out = &c.msgs[i]
		}
	}
	return out
}

// B5: a reconcile pass enforces the cost cap — over-budget tasks (reported by
// HaltOverBudgetTasks) get a budget_halt audit and an informational
// notification carrying the spend/cap.
func TestReconcileOnce_EnforcesBudgetCap(t *testing.T) {
	fs := newFakeStore()
	overT := uuid.New()
	fs.budgetHalts = []orch.BudgetHalt{{TaskID: overT, SpendUSD: 5.02, CapUSD: 5.00}}

	notifier := &captureNotifier{}
	rc := &orch.Reconciler{Store: fs, Log: discardLogger(), Notify: notifier, GlobalTaskBudgetUSD: 5.00}
	if _, err := rc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	// The over-budget task was halted, audited, and notified.
	if len(fs.haltedBudget) != 1 || fs.haltedBudget[0] != overT {
		t.Fatalf("haltedBudget = %v, want [%s]", fs.haltedBudget, overT)
	}
	var found bool
	for _, a := range fs.audits {
		if a.taskID == overT && a.action == "budget_halt" {
			found = true
		}
	}
	if !found {
		t.Errorf("no budget_halt audit for the over-budget task; audits=%+v", fs.audits)
	}
	var msg *approvalchannel.Message
	for i := range notifier.msgs {
		if notifier.msgs[i].TaskID == overT.String() {
			msg = &notifier.msgs[i]
		}
	}
	if msg == nil {
		t.Fatalf("no budget notification for the over-budget task")
	}
	if !strings.Contains(msg.Text, "5.02") || !strings.Contains(msg.Text, "5.00") {
		t.Errorf("budget notification should carry spend+cap, got %q", msg.Text)
	}
}
