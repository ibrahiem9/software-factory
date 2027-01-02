package orchestrator_test

import (
	"context"
	"sync"

	"github.com/google/uuid"

	orch "github.com/ibrahiem9/software-factory/internal/orchestrator"
	"github.com/ibrahiem9/software-factory/internal/worker"
)

// fakeStore is an in-memory orchestrator.Store for the HTTP and reconcile unit
// tests (the SQL itself is covered in store_integration_test.go).
type fakeStore struct {
	mu sync.Mutex

	projects map[string]orch.Project // repo_full_name -> project

	// ingestion state
	tasks           map[string]*fakeTask // "projectID|issue" -> task
	jobs            int                  // total jobs created (initial + force re-runs)
	lastRuntimeType string               // runtimeType of the most recent CreateTask

	// reconcile state
	rows       []orch.ReconcileRow
	inProgress map[uuid.UUID]bool
	completed  map[uuid.UUID]string

	// interactive state
	reopened     []uuid.UUID        // task ids passed to ReopenTask (reopened=true)
	notResumable map[uuid.UUID]bool // task ids ReopenTask should report not-resumable
	notFound     map[uuid.UUID]bool // task ids ReopenTask should report ErrTaskNotFound

	audits []fakeAudit

	projectErr error // injected error for ProjectByRepo

	// budget enforcement (B5)
	budgetHalts  []orch.BudgetHalt // returned by the next HaltOverBudgetTasks
	haltedBudget []uuid.UUID       // task ids HaltOverBudgetTasks reported
	budgetErr    error             // injected error for HaltOverBudgetTasks

	// PR-approval gate (B5)
	pendingPR          map[uuid.UUID]worker.PendingPR // task ids with a pending PR
	pendingPRMissing   map[uuid.UUID]bool             // task ids PendingPR should report ok=false
	pendingPRErr       error                          // injected error for PendingPR
	prCompleted        []uuid.UUID                    // task ids passed to CompletePRApproval
	prRejected         []uuid.UUID                    // task ids passed to RejectPRApproval
	prCompleteConflict map[uuid.UUID]bool             // task ids CompletePRApproval should report as a 0-row conflict

	// verification gate (H2)
	verifyEnqueued         []uuid.UUID                    // task ids passed to EnqueueVerifyJob (enqueued=true)
	verifyNotEnqueued      map[uuid.UUID]bool             // task ids EnqueueVerifyJob should report enqueued=false
	readPendingPR          map[uuid.UUID]worker.PendingPR // task ids with a pending PR readable by ReadPendingPR
	readPendingMissing     map[uuid.UUID]bool             // task ids ReadPendingPR should report ok=false
	verifyCompleted        []uuid.UUID                    // task ids passed to CompleteVerifiedTask
	verifyCompleteConflict map[uuid.UUID]bool             // task ids CompleteVerifiedTask should report ErrVerifyConflict
	verifyCancelled        []uuid.UUID                    // task ids passed to CancelVerifyGate

	// review gate (R1-R3)
	reviewEnqueued    []uuid.UUID
	reviewFixEnqueued []uuid.UUID
	reviews           map[string]orch.TaskReview // taskID|jobID -> review
	merged            map[uuid.UUID]string

	// Kubernetes Job observation
	observedJobIDs []uuid.UUID
}

type fakeTask struct {
	id     uuid.UUID
	status string
	branch string
	issue  int
}

type fakeAudit struct {
	taskID uuid.UUID
	action string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		projects:               map[string]orch.Project{},
		tasks:                  map[string]*fakeTask{},
		inProgress:             map[uuid.UUID]bool{},
		completed:              map[uuid.UUID]string{},
		notResumable:           map[uuid.UUID]bool{},
		notFound:               map[uuid.UUID]bool{},
		pendingPR:              map[uuid.UUID]worker.PendingPR{},
		pendingPRMissing:       map[uuid.UUID]bool{},
		prCompleteConflict:     map[uuid.UUID]bool{},
		verifyNotEnqueued:      map[uuid.UUID]bool{},
		readPendingPR:          map[uuid.UUID]worker.PendingPR{},
		readPendingMissing:     map[uuid.UUID]bool{},
		verifyCompleteConflict: map[uuid.UUID]bool{},
		reviews:                map[string]orch.TaskReview{},
		merged:                 map[uuid.UUID]string{},
	}
}

func reviewKey(taskID, jobID uuid.UUID) string {
	return taskID.String() + "|" + jobID.String()
}

func taskKey(projectID uuid.UUID, issue int) string {
	return projectID.String() + "|" + uuid.NewSHA1(uuid.Nil, []byte{byte(issue)}).String()
}

func (f *fakeStore) ProjectByRepo(_ context.Context, repo string) (orch.Project, error) {
	if f.projectErr != nil {
		return orch.Project{}, f.projectErr
	}
	p, ok := f.projects[repo]
	if !ok {
		return orch.Project{}, orch.ErrProjectNotFound
	}
	return p, nil
}

func (f *fakeStore) ListProjects(_ context.Context) ([]orch.Project, error) {
	if f.projectErr != nil {
		return nil, f.projectErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]orch.Project, 0, len(f.projects))
	for _, p := range f.projects {
		out = append(out, p)
	}
	return out, nil
}

func (f *fakeStore) CreateTask(_ context.Context, p orch.Project, issue orch.IssueRef, branch, runtimeType string, force bool) (orch.IngestResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastRuntimeType = runtimeType
	k := taskKey(p.ID, issue.Number)
	existing := f.tasks[k]
	if existing != nil && !force {
		return orch.IngestResult{Created: false, TaskID: existing.id, Branch: existing.branch}, nil
	}
	f.jobs++
	jobID := uuid.New()
	if existing != nil { // force re-run: reset, keep branch
		existing.status = "queued"
		return orch.IngestResult{Created: true, TaskID: existing.id, JobID: jobID, Branch: existing.branch}, nil
	}
	t := &fakeTask{id: uuid.New(), status: "queued", branch: branch, issue: issue.Number}
	f.tasks[k] = t
	return orch.IngestResult{Created: true, TaskID: t.id, JobID: jobID, Branch: branch}, nil
}

func (f *fakeStore) Reconcilable(_ context.Context, limit int) ([]orch.ReconcileRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit < len(f.rows) {
		return append([]orch.ReconcileRow(nil), f.rows[:limit]...), nil
	}
	return append([]orch.ReconcileRow(nil), f.rows...), nil
}

func (f *fakeStore) MarkTaskInProgress(_ context.Context, taskID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inProgress[taskID] = true
	return nil
}

func (f *fakeStore) CompleteTask(_ context.Context, taskID uuid.UUID, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completed[taskID] = status
	return nil
}

func (f *fakeStore) MarkJobFailed(_ context.Context, jobID uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observedJobIDs = append(f.observedJobIDs, jobID)
	return true, nil
}

func (f *fakeStore) ReopenTask(_ context.Context, taskID uuid.UUID) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notFound[taskID] {
		return uuid.UUID{}, false, orch.ErrTaskNotFound
	}
	if f.notResumable[taskID] {
		return uuid.UUID{}, false, nil
	}
	f.jobs++
	f.reopened = append(f.reopened, taskID)
	delete(f.completed, taskID)
	return uuid.New(), true, nil
}

// budgetHalts is what HaltOverBudgetTasks returns next; tests set it to simulate
// over-budget tasks. haltedBudget records which task ids were halted.
func (f *fakeStore) HaltOverBudgetTasks(_ context.Context, _ float64) ([]orch.BudgetHalt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.budgetErr != nil {
		return nil, f.budgetErr
	}
	out := f.budgetHalts
	f.budgetHalts = nil // halt is one-shot, like the real UPDATE flipping the flag
	for _, h := range out {
		f.haltedBudget = append(f.haltedBudget, h.TaskID)
	}
	return out, nil
}

func (f *fakeStore) PendingPR(_ context.Context, taskID uuid.UUID) (worker.PendingPR, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pendingPRErr != nil {
		return worker.PendingPR{}, false, f.pendingPRErr
	}
	if f.notFound[taskID] {
		return worker.PendingPR{}, false, orch.ErrTaskNotFound
	}
	if f.pendingPRMissing[taskID] {
		return worker.PendingPR{}, false, nil
	}
	req, ok := f.pendingPR[taskID]
	return req, ok, nil
}

func (f *fakeStore) CompletePRApproval(_ context.Context, taskID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prCompleteConflict[taskID] {
		return orch.ErrPRApprovalConflict
	}
	f.prCompleted = append(f.prCompleted, taskID)
	f.completed[taskID] = "completed"
	delete(f.pendingPR, taskID)
	return nil
}

func (f *fakeStore) RejectPRApproval(_ context.Context, taskID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prRejected = append(f.prRejected, taskID)
	f.completed[taskID] = "cancelled"
	delete(f.pendingPR, taskID)
	return nil
}

func (f *fakeStore) CancelVerifyGate(_ context.Context, taskID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifyCancelled = append(f.verifyCancelled, taskID)
	f.completed[taskID] = "cancelled"
	delete(f.readPendingPR, taskID)
	return nil
}

func (f *fakeStore) EnqueueVerifyJob(_ context.Context, taskID uuid.UUID) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notFound[taskID] {
		return uuid.UUID{}, false, orch.ErrTaskNotFound
	}
	if f.verifyNotEnqueued[taskID] {
		return uuid.UUID{}, false, nil
	}
	f.jobs++
	f.verifyEnqueued = append(f.verifyEnqueued, taskID)
	f.inProgress[taskID] = true
	return uuid.New(), true, nil
}

func (f *fakeStore) ReadPendingPR(_ context.Context, taskID uuid.UUID) (worker.PendingPR, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notFound[taskID] {
		return worker.PendingPR{}, false, orch.ErrTaskNotFound
	}
	if f.readPendingMissing[taskID] {
		return worker.PendingPR{}, false, nil
	}
	req, ok := f.readPendingPR[taskID]
	return req, ok, nil
}

func (f *fakeStore) CompleteVerifiedTask(_ context.Context, taskID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifyCompleted = append(f.verifyCompleted, taskID)
	if f.verifyCompleteConflict[taskID] {
		return orch.ErrVerifyConflict
	}
	f.completed[taskID] = "completed"
	delete(f.readPendingPR, taskID)
	return nil
}

func (f *fakeStore) AppendAudit(_ context.Context, taskID uuid.UUID, _, action string, _ []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, fakeAudit{taskID: taskID, action: action})
	return nil
}

func (f *fakeStore) EnqueueReviewJob(_ context.Context, taskID, _ uuid.UUID) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs++
	f.reviewEnqueued = append(f.reviewEnqueued, taskID)
	f.inProgress[taskID] = true
	return uuid.New(), true, nil
}

func (f *fakeStore) EnqueueReviewFixJob(_ context.Context, taskID, _ uuid.UUID) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs++
	f.reviewFixEnqueued = append(f.reviewFixEnqueued, taskID)
	return uuid.New(), true, nil
}

func (f *fakeStore) ReadTaskReview(_ context.Context, taskID, jobID uuid.UUID) (orch.TaskReview, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.reviews[reviewKey(taskID, jobID)]
	return r, ok, nil
}

func (f *fakeStore) CompleteMergedTask(_ context.Context, taskID uuid.UUID, mergedSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merged[taskID] = mergedSHA
	f.completed[taskID] = "completed"
	return nil
}
