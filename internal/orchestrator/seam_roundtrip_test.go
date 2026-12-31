package orchestrator_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/approvalchannel"
	"github.com/ibrahiem9/software-factory-public/internal/fakeslack"
	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
)

// TestApprovalSeamRoundTrip wires the whole ApprovalChannel seam in process:
// the orchestrator posts an approval request through approvalchannel → it lands
// in fake-Slack (visible at /api/messages and on the TUI) → the operator clicks
// Cancel on the TUI → fake-Slack forwards the signed block_actions callback to
// the orchestrator's /slack/interactive → the task is cancelled. This is the
// A14 acceptance path end to end (the smoke message + the interactive
// round-trip) with the only fake being the orchestrator's Postgres store.
func TestApprovalSeamRoundTrip(t *testing.T) {
	const secret = "shared-signing-secret"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fs := newFakeStore()
	taskID := uuid.New()

	// 1. Orchestrator HTTP surface (verifies signatures with `secret`).
	orchSrv := &orch.Server{
		Interactor: &orch.Interactor{Store: fs, Log: log, SigningSecret: secret},
		Log:        log,
	}
	orchTS := httptest.NewServer(orchSrv.Handler())
	defer orchTS.Close()

	// 2. fake-Slack, forwarding TUI clicks to the orchestrator, signed with `secret`.
	slackSvc := fakeslack.New(log, orchTS.URL+"/slack/interactive", secret)
	slackTS := httptest.NewServer(slackSvc.Handler())
	defer slackTS.Close()

	// 3. The orchestrator-side producer posts an approval request.
	notifier := approvalchannel.New(slackTS.URL, "", "agent-harness")
	if err := notifier.Post(context.Background(), approvalchannel.Message{
		Text:     "⛔ Task blocked. Resume to retry, or cancel.",
		TaskID:   taskID.String(),
		Approval: true,
	}); err != nil {
		t.Fatalf("notifier post: %v", err)
	}

	// 4. The smoke assertion: a Slack-shaped message with this task_id exists.
	msgsResp, err := http.Get(slackTS.URL + "/api/messages")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	var msgs []struct {
		TaskID   string `json:"task_id"`
		TS       string `json:"ts"`
		Approval bool   `json:"approval"`
	}
	_ = json.NewDecoder(msgsResp.Body).Decode(&msgs)
	msgsResp.Body.Close()
	if len(msgs) != 1 || msgs[0].TaskID != taskID.String() || !msgs[0].Approval {
		t.Fatalf("messages = %+v, want one approval for %s", msgs, taskID)
	}
	ts := msgs[0].TS

	// 5. Operator clicks Cancel on the TUI.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(slackTS.URL+"/ui/action", url.Values{"ts": {ts}, "action": {"cancel"}})
	if err != nil {
		t.Fatalf("ui action: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("ui action status = %d, body=%s", resp.StatusCode, body)
	}

	// 6. The orchestrator acted on the task.
	if fs.completed[taskID] != "cancelled" {
		t.Fatalf("task %s status = %q, want cancelled", taskID, fs.completed[taskID])
	}
	var sawCancel bool
	for _, a := range fs.audits {
		if a.taskID == taskID && a.action == "approval_cancel" {
			sawCancel = true
		}
	}
	if !sawCancel {
		t.Error("expected an approval_cancel audit event")
	}

	// 7. The approval is resolved → gone from the TUI's pending list.
	tuiResp, _ := http.Get(slackTS.URL + "/")
	tui, _ := io.ReadAll(tuiResp.Body)
	tuiResp.Body.Close()
	if strings.Contains(string(tui), taskID.String()) {
		t.Error("cancelled approval still listed as pending on the TUI")
	}
}
