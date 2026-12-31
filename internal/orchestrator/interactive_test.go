package orchestrator_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/fakeslack"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/slacksig"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

// interactiveBody builds the form-encoded request body fake-Slack would send.
func interactiveBody(t *testing.T, taskID uuid.UUID, action string) []byte {
	t.Helper()
	payload, err := fakeslack.BuildInteractivePayload(taskID.String(), action)
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	return []byte(url.Values{"payload": {string(payload)}}.Encode())
}

func newInteractor(t *testing.T, secret string) (*orch.Interactor, *fakeStore) {
	t.Helper()
	fs := newFakeStore()
	return &orch.Interactor{Store: fs, Log: discardLogger(), SigningSecret: secret}, fs
}

func auditActions(fs *fakeStore) []string {
	var out []string
	for _, a := range fs.audits {
		out = append(out, a.action)
	}
	return out
}

func TestInteractive_Resume(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionResume))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Applied || res.Decision != orch.DecisionResume {
		t.Errorf("result = %+v, want applied resume", res)
	}
	if len(fs.reopened) != 1 || fs.reopened[0] != taskID {
		t.Errorf("reopened = %v, want [%s]", fs.reopened, taskID)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_resume" {
		t.Errorf("audits = %v, want [approval_resume]", got)
	}
}

func TestInteractive_ResumeNotResumable(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()
	fs.notResumable[taskID] = true

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionResume))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if res.Applied {
		t.Error("Applied = true, want false for non-resumable task")
	}
	if len(fs.reopened) != 0 {
		t.Errorf("reopened = %v, want none", fs.reopened)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_resume_noop" {
		t.Errorf("audits = %v, want [approval_resume_noop]", got)
	}
}

func TestInteractive_Cancel(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()

	if _, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionCancel)); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if fs.completed[taskID] != "cancelled" {
		t.Errorf("completed[%s] = %q, want cancelled", taskID, fs.completed[taskID])
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_cancel" {
		t.Errorf("audits = %v, want [approval_cancel]", got)
	}
}

func TestInteractive_Defer(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()

	if _, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionDefer)); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if _, done := fs.completed[taskID]; done {
		t.Error("defer should not complete the task")
	}
	if len(fs.reopened) != 0 {
		t.Error("defer should not reopen the task")
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_defer" {
		t.Errorf("audits = %v, want [approval_defer]", got)
	}
}

// --- verification gate (H2) -------------------------------------------------

// Verify enqueues the external-resource verify job (the reconciler then opens the
// PR on pass); the Interactor does not open the PR itself.
func TestInteractive_Verify(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionVerify))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Applied || res.Decision != orch.DecisionVerify {
		t.Errorf("result = %+v, want applied verify", res)
	}
	if len(fs.verifyEnqueued) != 1 || fs.verifyEnqueued[0] != taskID {
		t.Errorf("verifyEnqueued = %v, want [%s]", fs.verifyEnqueued, taskID)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "verify_enqueued" {
		t.Errorf("audits = %v, want [verify_enqueued]", got)
	}
}

// Verify on a task no longer awaiting verification (EnqueueVerifyJob reports
// enqueued=false) is a benign no-op.
func TestInteractive_VerifyNotAwaitingIsNoop(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()
	fs.verifyNotEnqueued[taskID] = true

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionVerify))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if res.Applied {
		t.Error("Applied = true, want false when not awaiting verification")
	}
	if len(fs.verifyEnqueued) != 0 {
		t.Errorf("verifyEnqueued = %v, want none", fs.verifyEnqueued)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "verify_enqueue_noop" {
		t.Errorf("audits = %v, want [verify_enqueue_noop]", got)
	}
}

// Skip opens the held PR directly (an explicit human override) and completes the
// task, bypassing the verify job.
func TestInteractive_Skip(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 9, URL: "http://git/pr/9"}}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.readPendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/9-x", Base: "main"}

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionSkip))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Applied || res.Decision != orch.DecisionSkip {
		t.Errorf("result = %+v, want applied skip", res)
	}
	if prov.calls != 1 {
		t.Errorf("OpenPR calls = %d, want 1", prov.calls)
	}
	if len(fs.verifyCompleted) != 1 || fs.verifyCompleted[0] != taskID {
		t.Errorf("verifyCompleted = %v, want [%s]", fs.verifyCompleted, taskID)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "verify_skip_pr_open" {
		t.Errorf("audits = %v, want [verify_skip_pr_open]", got)
	}
}

// Skip with nothing pending (task already moved on) is a benign no-op — no PR.
func TestInteractive_SkipNoPendingIsNoop(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.readPendingMissing[taskID] = true

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionSkip))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if res.Applied {
		t.Error("Applied = true, want false when nothing is pending")
	}
	if prov.calls != 0 {
		t.Errorf("OpenPR calls = %d, want 0", prov.calls)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "verify_skip_noop" {
		t.Errorf("audits = %v, want [verify_skip_noop]", got)
	}
}

// Skip races a concurrent completion: the PR opens (and is audited) but the task
// had already moved on, so CompleteVerifiedTask reports ErrVerifyConflict. The
// operator is told honestly (Applied=false) rather than a false clean completion.
func TestInteractive_SkipConflictReportsHonestly(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 9, URL: "http://git/pr/9"}}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.readPendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/9-x", Base: "main"}
	fs.verifyCompleteConflict[taskID] = true

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionSkip))
	if err != nil {
		t.Fatalf("handle: %v", err) // a conflict is not an error — it's a reported outcome
	}
	if res.Applied {
		t.Error("Applied = true, want false on a verify conflict")
	}
	if prov.calls != 1 {
		t.Errorf("OpenPR calls = %d, want 1 (PR still opened before the conflict)", prov.calls)
	}
	// The open must be on the audit trail even though the completion conflicted.
	if got := auditActions(fs); len(got) != 1 || got[0] != "verify_skip_pr_open" {
		t.Errorf("audits = %v, want [verify_skip_pr_open]", got)
	}
}

// Cancel on a parked verify task abandons the gate: the task is cancelled, no PR
// is opened, and the provider is never touched (the escape hatch for a Tier-1
// resource that can't be provisioned).
func TestInteractive_CancelVerify(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionCancelVerify))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Applied || res.Decision != orch.DecisionCancelVerify {
		t.Errorf("result = %+v, want applied cancel_verify", res)
	}
	if len(fs.verifyCancelled) != 1 || fs.verifyCancelled[0] != taskID {
		t.Errorf("verifyCancelled = %v, want [%s]", fs.verifyCancelled, taskID)
	}
	if prov.calls != 0 {
		t.Errorf("OpenPR calls = %d, want 0 (cancel opens no PR)", prov.calls)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "verify_cancel" {
		t.Errorf("audits = %v, want [verify_cancel]", got)
	}
}

// Skip without a configured provider errors (can't open the PR) and doesn't
// touch the store.
func TestInteractive_SkipWithoutProviderErrors(t *testing.T) {
	fs := newFakeStore()
	in := &orch.Interactor{Store: fs, Log: discardLogger()} // Provider nil
	taskID := uuid.New()
	fs.readPendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/x", Base: "main"}

	if _, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionSkip)); err == nil {
		t.Fatal("expected an error when no provider is configured")
	}
	if len(fs.verifyCompleted) != 0 {
		t.Errorf("verifyCompleted = %v, want none (decision not applied)", fs.verifyCompleted)
	}
}

// --- PR-approval gate (B5) --------------------------------------------------

// fakeProvider records the OpenPR request and returns a programmable result/err.
type fakeProvider struct {
	gotReq gitprovider.OpenPRRequest
	pr     gitprovider.PullRequest
	err    error
	calls  int
}

func (f *fakeProvider) OpenPR(_ context.Context, req gitprovider.OpenPRRequest) (gitprovider.PullRequest, error) {
	f.calls++
	f.gotReq = req
	return f.pr, f.err
}

func TestInteractive_ApproveOpensPR(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 42, URL: "http://git/pr/42"}}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.pendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Title: "t", Body: "b", Head: "feat/9-x", Base: "main"}

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionApprove))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Applied || res.Decision != orch.DecisionApprove {
		t.Errorf("result = %+v, want applied approve", res)
	}
	if prov.calls != 1 || prov.gotReq.Head != "feat/9-x" || prov.gotReq.Base != "main" || prov.gotReq.Owner != "octo" {
		t.Errorf("OpenPR req = %+v (calls=%d), want the persisted request replayed", prov.gotReq, prov.calls)
	}
	if len(fs.prCompleted) != 1 || fs.prCompleted[0] != taskID {
		t.Errorf("prCompleted = %v, want [%s]", fs.prCompleted, taskID)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_pr_open" {
		t.Errorf("audits = %v, want [approval_pr_open]", got)
	}
}

func TestInteractive_ApproveNoPendingIsNoop(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.pendingPRMissing[taskID] = true // not awaiting approval

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionApprove))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if res.Applied {
		t.Error("Applied = true, want false when nothing is pending")
	}
	if prov.calls != 0 {
		t.Errorf("OpenPR called %d times, want 0", prov.calls)
	}
	if len(fs.prCompleted) != 0 {
		t.Errorf("prCompleted = %v, want none", fs.prCompleted)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_pr_open_noop" {
		t.Errorf("audits = %v, want [approval_pr_open_noop]", got)
	}
}

// Approve without a configured provider errors (rather than silently no-oping),
// and must NOT touch the store — the operator's decision wasn't applied.
func TestInteractive_ApproveWithoutProviderErrors(t *testing.T) {
	fs := newFakeStore()
	in := &orch.Interactor{Store: fs, Log: discardLogger()} // Provider nil
	taskID := uuid.New()
	fs.pendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/x", Base: "main"}

	if _, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionApprove)); err == nil {
		t.Fatal("expected an error when no provider is configured")
	}
	if len(fs.prCompleted) != 0 {
		t.Errorf("prCompleted = %v, want none (decision not applied)", fs.prCompleted)
	}
}

// A provider failure surfaces as an error (so fake-Slack reverts the claim) and
// leaves the task parked — CompletePRApproval is not called.
func TestInteractive_ApproveProviderFailureLeavesParked(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{err: errors.New("github 500")}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.pendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/x", Base: "main"}

	if _, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionApprove)); err == nil {
		t.Fatal("expected the provider error to surface")
	}
	if len(fs.prCompleted) != 0 {
		t.Errorf("prCompleted = %v, want none — the PR didn't open", fs.prCompleted)
	}
}

// A concurrent reject/cancel between the pending read and the finalize leaves
// CompletePRApproval matching 0 rows: the PR is opened (and audited) but the
// approval reports the conflict honestly rather than a clean completion.
func TestInteractive_ApproveConflictAfterOpen(t *testing.T) {
	fs := newFakeStore()
	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 42, URL: "http://git/pr/42"}}
	in := &orch.Interactor{Store: fs, Log: discardLogger(), Provider: prov}
	taskID := uuid.New()
	fs.pendingPR[taskID] = worker.PendingPR{Owner: "octo", Repo: "demo", Head: "feat/x", Base: "main"}
	fs.prCompleteConflict[taskID] = true

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionApprove))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if res.Applied {
		t.Error("Applied = true, want false on a finalize conflict")
	}
	if prov.calls != 1 {
		t.Errorf("OpenPR calls = %d, want 1 (the PR is still opened)", prov.calls)
	}
	// The open is audited even though the finalize conflicted.
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_pr_open" {
		t.Errorf("audits = %v, want [approval_pr_open]", got)
	}
}

func TestInteractive_RejectCancels(t *testing.T) {
	in, fs := newInteractor(t, "")
	taskID := uuid.New()

	res, err := in.Handle(context.Background(), http.Header{}, interactiveBody(t, taskID, orch.DecisionReject))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Applied || res.Decision != orch.DecisionReject {
		t.Errorf("result = %+v, want applied reject", res)
	}
	if len(fs.prRejected) != 1 || fs.prRejected[0] != taskID {
		t.Errorf("prRejected = %v, want [%s]", fs.prRejected, taskID)
	}
	if got := auditActions(fs); len(got) != 1 || got[0] != "approval_pr_reject" {
		t.Errorf("audits = %v, want [approval_pr_reject]", got)
	}
}

func TestInteractive_BadPayload(t *testing.T) {
	in, _ := newInteractor(t, "")
	cases := map[string][]byte{
		"missing payload": []byte("foo=bar"),
		"bad json":        []byte(url.Values{"payload": {"{not json"}}.Encode()),
		"no actions":      []byte(url.Values{"payload": {`{"type":"block_actions","actions":[]}`}}.Encode()),
		"bad task id":     []byte(url.Values{"payload": {`{"actions":[{"action_id":"resume","value":"not-a-uuid"}]}`}}.Encode()),
	}
	for name, body := range cases {
		if _, err := in.Handle(context.Background(), http.Header{}, body); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// --- HTTP layer (signature handling) ----------------------------------------

func newInteractiveServer(t *testing.T, secret string) (*httptest.Server, *fakeStore) {
	t.Helper()
	in, fs := newInteractor(t, secret)
	srv := &orch.Server{Interactor: in, Log: discardLogger()}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, fs
}

func TestInteractiveHTTP_SignedRoundTrip(t *testing.T) {
	const secret = "sign-me"
	ts, fs := newInteractiveServer(t, secret)
	taskID := uuid.New()
	body := interactiveBody(t, taskID, orch.DecisionCancel)

	now := time.Now().Unix()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/slack/interactive", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(slacksig.HeaderTimestamp, strconv.FormatInt(now, 10))
	req.Header.Set(slacksig.HeaderSignature, slacksig.Sign(secret, now, body))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if fs.completed[taskID] != "cancelled" {
		t.Errorf("task not cancelled: %v", fs.completed)
	}
}

func TestInteractiveHTTP_UnknownTaskIsBenignAck(t *testing.T) {
	// A stale resume for a deleted task must ack 200 (not 500) so the sender
	// stops retrying a dead interaction.
	ts, fs := newInteractiveServer(t, "")
	taskID := uuid.New()
	fs.notFound[taskID] = true

	resp, err := http.Post(ts.URL+"/slack/interactive", "application/x-www-form-urlencoded",
		strings.NewReader(string(interactiveBody(t, taskID, orch.DecisionResume))))
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 for unknown task", resp.StatusCode)
	}
	if len(fs.reopened) != 0 {
		t.Error("unknown task should not be reopened")
	}
}

func TestInteractiveHTTP_RejectsBadSignature(t *testing.T) {
	ts, fs := newInteractiveServer(t, "the-secret")
	taskID := uuid.New()
	body := interactiveBody(t, taskID, orch.DecisionCancel)

	now := time.Now().Unix()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/slack/interactive", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(slacksig.HeaderTimestamp, strconv.FormatInt(now, 10))
	req.Header.Set(slacksig.HeaderSignature, "v0=deadbeef")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if len(fs.completed) != 0 {
		t.Error("task acted on despite bad signature")
	}
}
