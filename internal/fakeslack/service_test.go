package fakeslack

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/slacksig"
)

func testService(t *testing.T, interactiveURL, secret string) (*Service, *httptest.Server) {
	t.Helper()
	svc := New(slog.New(slog.NewTextHandler(io.Discard, nil)), interactiveURL, secret)
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)
	return svc, srv
}

func postJSON(t *testing.T, base, path, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(base+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func listMessages(t *testing.T, base string) []Message {
	t.Helper()
	resp, err := http.Get(base + "/api/messages")
	if err != nil {
		t.Fatalf("GET /api/messages: %v", err)
	}
	defer resp.Body.Close()
	var msgs []Message
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	return msgs
}

func TestPostMessageMetadataExtraction(t *testing.T) {
	_, srv := testService(t, "", "")
	resp := postJSON(t, srv.URL, "/api/chat.postMessage", `{
		"channel":"agent-harness",
		"text":"⛔ Task blocked.",
		"metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-42","approval":true}}
	}`)
	defer resp.Body.Close()
	var ack map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&ack)
	if ack["ok"] != true {
		t.Fatalf("ack not ok: %v", ack)
	}

	msgs := listMessages(t, srv.URL)
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d", len(msgs))
	}
	m := msgs[0]
	if m.TaskID != "task-42" {
		t.Errorf("task_id = %q, want task-42", m.TaskID)
	}
	if !m.Approval {
		t.Error("approval = false, want true (from event_type approval_request)")
	}
}

func TestPostMessageFormEncodedTopLevelTaskID(t *testing.T) {
	_, srv := testService(t, "", "")
	form := url.Values{"channel": {"c"}, "text": {"hi"}, "task_id": {"t-9"}}
	resp, err := http.Post(srv.URL+"/api/chat.postMessage", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	msgs := listMessages(t, srv.URL)
	if len(msgs) != 1 || msgs[0].TaskID != "t-9" {
		t.Fatalf("want one message with task_id t-9, got %+v", msgs)
	}
}

func TestListMessagesEmptyIsArray(t *testing.T) {
	_, srv := testService(t, "", "")
	resp, err := http.Get(srv.URL + "/api/messages")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if strings.TrimSpace(string(raw)) != "[]" {
		t.Errorf("empty body = %q, want []", raw)
	}
}

func TestTUIRendersPendingApproval(t *testing.T) {
	_, srv := testService(t, "", "")
	postJSON(t, srv.URL, "/api/chat.postMessage", `{"text":"needs a decision","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-7"}}}`).Body.Close()
	// A non-approval message should NOT appear in the pending list.
	postJSON(t, srv.URL, "/api/chat.postMessage", `{"text":"fyi","task_id":"task-8"}`).Body.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get tui: %v", err)
	}
	defer resp.Body.Close()
	html, _ := io.ReadAll(resp.Body)
	body := string(html)
	for _, want := range []string{"task-7", "needs a decision", `value="resume"`, `value="defer"`, `value="cancel"`} {
		if !strings.Contains(body, want) {
			t.Errorf("TUI missing %q", want)
		}
	}
	if strings.Contains(body, "task-8") {
		t.Error("TUI should not list the non-approval message task-8")
	}
}

// B5: a PR-gate approval (kind=pr_gate) renders Approve/Reject buttons, not the
// recovery Resume/Defer/Cancel set.
func TestTUIRendersPRGateButtons(t *testing.T) {
	_, srv := testService(t, "", "")
	postJSON(t, srv.URL, "/api/chat.postMessage",
		`{"text":"PR held","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-pr","kind":"pr_gate"}}}`).Body.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get tui: %v", err)
	}
	defer resp.Body.Close()
	html, _ := io.ReadAll(resp.Body)
	body := string(html)
	for _, want := range []string{"task-pr", `value="approve"`, `value="reject"`} {
		if !strings.Contains(body, want) {
			t.Errorf("PR-gate TUI missing %q", want)
		}
	}
	for _, notWant := range []string{`value="resume"`, `value="defer"`} {
		if strings.Contains(body, notWant) {
			t.Errorf("PR-gate TUI should not show recovery button %q", notWant)
		}
	}
}

// H2: a verify-gate approval (kind=verify_gate) renders Verify/Skip buttons, not
// the PR-gate or recovery sets.
func TestTUIRendersVerifyGateButtons(t *testing.T) {
	_, srv := testService(t, "", "")
	postJSON(t, srv.URL, "/api/chat.postMessage",
		`{"text":"verify held","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-v","kind":"verify_gate"}}}`).Body.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get tui: %v", err)
	}
	defer resp.Body.Close()
	html, _ := io.ReadAll(resp.Body)
	body := string(html)
	for _, want := range []string{"task-v", `value="verify"`, `value="skip"`, `value="cancel_verify"`} {
		if !strings.Contains(body, want) {
			t.Errorf("verify-gate TUI missing %q", want)
		}
	}
	for _, notWant := range []string{`value="approve"`, `value="resume"`} {
		if strings.Contains(body, notWant) {
			t.Errorf("verify-gate TUI should not show %q", notWant)
		}
	}
}

// H2: the verify button forwards an action_id=verify block_actions payload.
func TestActionForwardsVerify(t *testing.T) {
	var gotPayload string
	orchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(b))
		gotPayload = vals.Get("payload")
		w.WriteHeader(http.StatusOK)
	}))
	defer orchSrv.Close()

	_, srv := testService(t, orchSrv.URL, "")
	postJSON(t, srv.URL, "/api/chat.postMessage",
		`{"text":"verify held","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-v","kind":"verify_gate"}}}`).Body.Close()
	ts := listMessages(t, srv.URL)[0].TS

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(srv.URL+"/ui/action", url.Values{"ts": {ts}, "action": {"verify"}})
	if err != nil {
		t.Fatalf("post action: %v", err)
	}
	resp.Body.Close()
	if !strings.Contains(gotPayload, `"action_id":"verify"`) {
		t.Errorf("forwarded payload = %q, want action_id verify", gotPayload)
	}
}

// B5: the approve button forwards an action_id=approve block_actions payload.
func TestActionForwardsApprove(t *testing.T) {
	var gotPayload string
	orchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(b))
		gotPayload = vals.Get("payload")
		w.WriteHeader(http.StatusOK)
	}))
	defer orchSrv.Close()

	_, srv := testService(t, orchSrv.URL, "")
	postJSON(t, srv.URL, "/api/chat.postMessage",
		`{"text":"PR held","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-pr","kind":"pr_gate"}}}`).Body.Close()
	ts := listMessages(t, srv.URL)[0].TS

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(srv.URL+"/ui/action", url.Values{"ts": {ts}, "action": {"approve"}})
	if err != nil {
		t.Fatalf("post action: %v", err)
	}
	resp.Body.Close()
	if !strings.Contains(gotPayload, `"action_id":"approve"`) {
		t.Errorf("forwarded payload = %q, want action_id approve", gotPayload)
	}
}

// TestActionForwardsSignedInteractive drives a TUI button click end to end: the
// resolved approval forwards a signed, form-encoded block_actions payload to a
// stub orchestrator, and the message becomes resolved (off the pending list).
func TestActionForwardsSignedInteractive(t *testing.T) {
	const secret = "test-signing-secret"

	var gotCT, gotPayload string
	var sigOK bool
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotCT = r.Header.Get("Content-Type")
		sigOK = slacksig.Verify(secret, r.Header.Get(slacksig.HeaderTimestamp), r.Header.Get(slacksig.HeaderSignature), body, time.Now()) == nil
		vals, _ := url.ParseQuery(string(body))
		gotPayload = vals.Get("payload")
		w.WriteHeader(http.StatusOK)
	}))
	defer orch.Close()

	_, srv := testService(t, orch.URL, secret)
	postJSON(t, srv.URL, "/api/chat.postMessage", `{"text":"approve me","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-99"}}}`).Body.Close()

	ts := listMessages(t, srv.URL)[0].TS

	// Click "resume". Use a client that does not auto-follow the redirect.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	form := url.Values{"ts": {ts}, "action": {"resume"}}
	resp, err := client.PostForm(srv.URL+"/ui/action", form)
	if err != nil {
		t.Fatalf("action: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("action status = %d, body=%s", resp.StatusCode, b)
	}

	if gotCT != "application/x-www-form-urlencoded" {
		t.Errorf("forwarded content-type = %q", gotCT)
	}
	if !sigOK {
		t.Error("forwarded signature did not verify")
	}
	var payload struct {
		Type    string `json:"type"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(gotPayload), &payload); err != nil {
		t.Fatalf("decode forwarded payload %q: %v", gotPayload, err)
	}
	if payload.Type != "block_actions" || len(payload.Actions) != 1 {
		t.Fatalf("bad payload shape: %+v", payload)
	}
	if payload.Actions[0].ActionID != "resume" || payload.Actions[0].Value != "task-99" {
		t.Errorf("action = %+v, want resume/task-99", payload.Actions[0])
	}

	// The approval is resolved → no longer pending.
	resp2, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get tui: %v", err)
	}
	defer resp2.Body.Close()
	html, _ := io.ReadAll(resp2.Body)
	if strings.Contains(string(html), "approve me") {
		t.Error("resolved approval still shown as pending")
	}
}

// TestActionForwardFailureKeepsPending verifies that when forwarding to the
// orchestrator fails, the operator's decision is not silently lost: the
// approval stays pending so it can be retried.
func TestActionForwardFailureKeepsPending(t *testing.T) {
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError) // orchestrator down / erroring
	}))
	defer orch.Close()

	_, srv := testService(t, orch.URL, "")
	postJSON(t, srv.URL, "/api/chat.postMessage", `{"text":"approve me","metadata":{"event_type":"approval_request","event_payload":{"task_id":"task-77"}}}`).Body.Close()
	ts := listMessages(t, srv.URL)[0].TS

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(srv.URL+"/ui/action", url.Values{"ts": {ts}, "action": {"resume"}})
	if err != nil {
		t.Fatalf("action: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 on forward failure", resp.StatusCode)
	}

	// The approval must still be pending (decision reverted) so it can be retried.
	msgs := listMessages(t, srv.URL)
	if len(msgs) != 1 || msgs[0].Resolved {
		t.Fatalf("message after failed forward = %+v, want still-unresolved", msgs)
	}
	tuiResp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get tui: %v", err)
	}
	defer tuiResp.Body.Close()
	html, _ := io.ReadAll(tuiResp.Body)
	if !strings.Contains(string(html), "task-77") {
		t.Error("failed-forward approval should still be listed as pending")
	}
}

func TestActionUnknownTS(t *testing.T) {
	_, srv := testService(t, "", "")
	form := url.Values{"ts": {"nope"}, "action": {"resume"}}
	resp, err := http.PostForm(srv.URL+"/ui/action", form)
	if err != nil {
		t.Fatalf("action: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

func TestActionInvalidAction(t *testing.T) {
	_, srv := testService(t, "", "")
	form := url.Values{"ts": {"x"}, "action": {"frobnicate"}}
	resp, err := http.PostForm(srv.URL+"/ui/action", form)
	if err != nil {
		t.Fatalf("action: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}
