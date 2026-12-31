// Package fakeslack is the local ApprovalChannel substitute: a Slack-Web-API-
// shaped HTTP service. It accepts chat.postMessage, exposes the message log at
// /api/messages for smoke assertions, and serves a web TUI where the operator
// resolves pending approvals — each click round-trips a Slack block_actions
// payload (form-encoded payload=, v0-signed) into the orchestrator's
// /slack/interactive. See local-setup-plan.md §"Substitution-seam mapping".
package fakeslack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/slacksig"
)

// maxBody caps request bodies (Slack payloads are small; generous headroom).
const maxBody = 1 << 20

// Service is the fake-Slack HTTP surface.
type Service struct {
	store *store
	log   *slog.Logger

	// InteractiveURL is the orchestrator endpoint a TUI button click forwards
	// the block_actions payload to. Empty disables forwarding (the approval is
	// still marked resolved locally — useful in tests that assert the store).
	InteractiveURL string
	// SigningSecret signs forwarded callbacks (slacksig v0). Empty → unsigned.
	SigningSecret string

	HTTP *http.Client
	now  func() time.Time // injectable clock for tests
}

// New builds a Service. interactiveURL/signingSecret may be empty (local
// default forwards unsigned; tests may leave the URL empty).
func New(log *slog.Logger, interactiveURL, signingSecret string) *Service {
	return &Service{
		store:          newStore(),
		log:            log,
		InteractiveURL: interactiveURL,
		SigningSecret:  signingSecret,
		HTTP:           &http.Client{Timeout: 5 * time.Second},
		now:            time.Now,
	}
}

// Handler wires the routes.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/chat.postMessage", s.handlePostMessage)
	mux.HandleFunc("GET /api/messages", s.handleListMessages)
	mux.HandleFunc("GET /", s.handleTUI)
	mux.HandleFunc("POST /ui/action", s.handleAction)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// --- chat.postMessage --------------------------------------------------------

// postMessageRequest is the subset of Slack chat.postMessage we accept. We read
// JSON (what the ApprovalChannel client sends) and also tolerate top-level
// task_id/approval as a convenience for hand-crafted form/JSON posts.
type postMessageRequest struct {
	Channel  string `json:"channel"`
	Text     string `json:"text"`
	TaskID   string `json:"task_id"` // convenience; metadata.event_payload wins
	Approval bool   `json:"approval"`
	Kind     string `json:"kind"` // convenience; metadata.event_payload.kind wins
	Metadata *struct {
		EventType    string         `json:"event_type"`
		EventPayload map[string]any `json:"event_payload"`
	} `json:"metadata"`
}

func (s *Service) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.writeSlackErr(w, "read_failed")
		return
	}
	var req postMessageRequest
	if err := decodeSlackBody(r.Header.Get("Content-Type"), body, &req); err != nil {
		s.writeSlackErr(w, "invalid_payload")
		return
	}

	taskID, approval, kind := req.TaskID, req.Approval, req.Kind
	if req.Metadata != nil {
		if req.Metadata.EventType == "approval_request" {
			approval = true
		}
		if ep := req.Metadata.EventPayload; ep != nil {
			if v, ok := ep["task_id"].(string); ok && v != "" {
				taskID = v
			}
			if v, ok := ep["approval"].(bool); ok {
				approval = approval || v
			}
			if v, ok := ep["kind"].(string); ok && v != "" {
				kind = v
			}
		}
	}

	msg := s.store.add(s.now(), req.Channel, req.Text, taskID, approval, kind)
	s.log.Info("chat.postMessage", "ts", msg.TS, "task_id", taskID, "approval", approval, "kind", kind)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"channel": msg.Channel,
		"ts":      msg.TS,
		"message": map[string]any{"text": msg.Text},
	})
}

func (s *Service) handleListMessages(w http.ResponseWriter, _ *http.Request) {
	msgs := s.store.list()
	if msgs == nil {
		msgs = []Message{} // emit [] not null so jq assertions are clean
	}
	s.writeJSON(w, http.StatusOK, msgs)
}

// --- web TUI -----------------------------------------------------------------

var tuiTmpl = template.Must(template.New("tui").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>fake-Slack approvals</title>
<style>
 body{font-family:system-ui,sans-serif;margin:2rem;max-width:48rem}
 h1{font-size:1.3rem} .empty{color:#666}
 .card{border:1px solid #ccc;border-radius:8px;padding:1rem;margin:.75rem 0}
 .task{font-family:monospace;color:#555;font-size:.85rem}
 form{display:inline} button{margin-right:.5rem;padding:.4rem .8rem;cursor:pointer}
 .resume{background:#2e7d32;color:#fff;border:0;border-radius:4px}
 .defer{background:#f9a825;color:#000;border:0;border-radius:4px}
 .cancel{background:#c62828;color:#fff;border:0;border-radius:4px}
 .approve{background:#1565c0;color:#fff;border:0;border-radius:4px}
 .reject{background:#c62828;color:#fff;border:0;border-radius:4px}
 .verify{background:#00695c;color:#fff;border:0;border-radius:4px}
 .skip{background:#757575;color:#fff;border:0;border-radius:4px}
</style></head><body>
<h1>Pending approvals</h1>
{{if not .}}<p class="empty">No pending approvals.</p>{{end}}
{{range .}}
<div class="card">
  <div>{{.Text}}</div>
  <div class="task">task {{.TaskID}} · {{.TS}}</div>
  <form method="post" action="/ui/action">
    <input type="hidden" name="ts" value="{{.TS}}">
    {{if eq .Kind "pr_gate"}}
    <button class="approve" name="action" value="approve">Approve &amp; open PR</button>
    <button class="reject"  name="action" value="reject">Reject</button>
    {{else if eq .Kind "verify_gate"}}
    <button class="verify" name="action" value="verify">Verify (run check)</button>
    <button class="skip"   name="action" value="skip">Skip &amp; open PR</button>
    <button class="cancel" name="action" value="cancel_verify">Cancel (no PR)</button>
    {{else}}
    <button class="resume" name="action" value="resume">Resume</button>
    <button class="defer"  name="action" value="defer">Defer</button>
    <button class="cancel" name="action" value="cancel">Cancel</button>
    {{end}}
  </form>
</div>
{{end}}
</body></html>`))

func (s *Service) handleTUI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tuiTmpl.Execute(w, s.store.pending()); err != nil {
		s.log.Error("render tui", "err", err)
	}
}

// validActions are the operator decisions the TUI offers: the recovery set
// (resume/defer/cancel), the PR-gate set (approve/reject, B5), and the verify-gate
// set (verify/skip/cancel_verify, H2).
var validActions = map[string]bool{
	"resume": true, "defer": true, "cancel": true,
	"approve": true, "reject": true,
	"verify": true, "skip": true, "cancel_verify": true,
}

func (s *Service) handleAction(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	ts := r.PostForm.Get("ts")
	action := r.PostForm.Get("action")
	if !validActions[action] {
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	msg, ok := s.store.resolve(ts, action, s.now())
	if !ok {
		http.Error(w, "no such pending approval", http.StatusNotFound)
		return
	}
	if err := s.forwardInteractive(r.Context(), msg, action); err != nil {
		// Forwarding failed — revert the claim so the approval returns to the
		// pending list and the operator can retry, rather than silently losing
		// the decision (the orchestrator never heard it).
		s.store.unresolve(ts)
		s.log.Error("forward interactive", "ts", ts, "action", action, "err", err)
		http.Error(w, "forward to orchestrator failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- interactive forwarding --------------------------------------------------

// BuildInteractivePayload returns the Slack block_actions JSON for a decision
// on the given task — the body fake-Slack posts as payload= to the orchestrator.
// Exported so the orchestrator's tests can build the exact same shape.
func BuildInteractivePayload(taskID, action string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type": "block_actions",
		"user": map[string]any{"id": "operator", "name": "operator"},
		"actions": []map[string]any{{
			"type":      "button",
			"action_id": action,
			"value":     taskID,
		}},
		"metadata": map[string]any{"task_id": taskID},
	})
}

func (s *Service) forwardInteractive(ctx context.Context, msg Message, action string) error {
	if s.InteractiveURL == "" {
		return nil // forwarding disabled
	}
	payloadJSON, err := BuildInteractivePayload(msg.TaskID, action)
	if err != nil {
		return fmt.Errorf("build payload: %w", err)
	}
	// Slack interactive callbacks are application/x-www-form-urlencoded with the
	// JSON in payload=.
	form := url.Values{"payload": {string(payloadJSON)}}
	body := []byte(form.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.InteractiveURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if s.SigningSecret != "" {
		ts := s.now().Unix()
		req.Header.Set(slacksig.HeaderTimestamp, strconv.FormatInt(ts, 10))
		req.Header.Set(slacksig.HeaderSignature, slacksig.Sign(s.SigningSecret, ts, body))
	}

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("post: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("orchestrator status %d: %s", resp.StatusCode, rb)
	}
	return nil
}

// --- helpers -----------------------------------------------------------------

// decodeSlackBody reads either a JSON body or a urlencoded form (Slack accepts
// both for Web API calls) into req.
func decodeSlackBody(contentType string, body []byte, req *postMessageRequest) error {
	if strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		vals, err := url.ParseQuery(string(body))
		if err != nil {
			return err
		}
		req.Channel = vals.Get("channel")
		req.Text = vals.Get("text")
		req.TaskID = vals.Get("task_id")
		req.Approval, _ = strconv.ParseBool(vals.Get("approval"))
		return nil
	}
	return json.Unmarshal(body, req)
}

func (s *Service) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Service) writeSlackErr(w http.ResponseWriter, code string) {
	// Slack reports app errors at HTTP 200 with {"ok":false,"error":...}.
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": code})
}
