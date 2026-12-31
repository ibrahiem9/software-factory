// Package approvalchannel is the ApprovalChannel substitution seam
// (local-setup-plan.md §"Substitution-seam mapping"). The orchestrator posts
// task-lifecycle notifications and approval requests through a Channel; in
// local mode that Channel is a Slack-API-shaped client pointed at the
// fake-Slack service, in EKS it is the same client pointed at Slack's Web API.
// Selection lives in config, not in per-call branches — both backends speak
// chat.postMessage, so there is one client and one code path.
package approvalchannel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Message is the harness-level notification. It maps onto a Slack
// chat.postMessage: Text becomes the message body, and TaskID + Approval ride
// in Slack's metadata.event_payload so the fake-Slack store can expose them at
// /api/messages (the smoke assertion selects on task_id) and the TUI can show
// approval requests with action buttons.
type Message struct {
	Channel  string // Slack channel id/name; defaults to the client's channel when empty
	Text     string
	TaskID   string
	Approval bool // true → the operator must decide
	// Kind discriminates the approval's decision shape so the TUI shows the right
	// buttons: "" (default) is a recovery approval (Resume/Defer/Cancel);
	// KindPRGate is a PR-open approval (Approve/Reject, B5). Ignored when Approval
	// is false. Rides in metadata.event_payload.kind.
	Kind string
}

// Approval kinds (Message.Kind). Empty string is the default recovery approval.
const (
	// KindPRGate marks a PR-open approval request (B5): the operator Approves to
	// open the held PR, or Rejects to cancel the task.
	KindPRGate = "pr_gate"
	// KindVerifyGate marks an external-resource verification request (H2): the
	// operator provisions the resource and Verifies (run the verify Job), or Skips
	// (open the held PR without running it).
	KindVerifyGate = "verify_gate"
)

// Channel posts harness notifications to the approval surface.
type Channel interface {
	Post(ctx context.Context, msg Message) error
}

// Noop is the disabled channel — used when no Slack base URL is configured, so
// the orchestrator runs cleanly without an approval surface.
type Noop struct{}

func (Noop) Post(context.Context, Message) error { return nil }

// SlackClient posts chat.postMessage to a Slack-API-shaped endpoint (real Slack
// or fake-Slack). BaseURL is the API root (no trailing slash); the call hits
// {BaseURL}/api/chat.postMessage.
type SlackClient struct {
	BaseURL        string
	Token          string // Bearer token; empty in local mode (fake-Slack ignores auth)
	DefaultChannel string
	HTTP           *http.Client
}

// New returns the configured Channel. A blank baseURL selects Noop so the
// orchestrator degrades gracefully when the approval seam isn't wired.
func New(baseURL, token, defaultChannel string) Channel {
	if baseURL == "" {
		return Noop{}
	}
	return &SlackClient{
		BaseURL:        baseURL,
		Token:          token,
		DefaultChannel: defaultChannel,
		HTTP:           &http.Client{Timeout: 5 * time.Second},
	}
}

// chatPostMessageRequest is the subset of Slack's chat.postMessage we emit.
type chatPostMessageRequest struct {
	Channel  string    `json:"channel"`
	Text     string    `json:"text"`
	Metadata *metadata `json:"metadata,omitempty"`
}

type metadata struct {
	EventType    string         `json:"event_type"`
	EventPayload map[string]any `json:"event_payload"`
}

func (c *SlackClient) Post(ctx context.Context, msg Message) error {
	channel := msg.Channel
	if channel == "" {
		channel = c.DefaultChannel
	}
	eventType := "task_notification"
	if msg.Approval {
		eventType = "approval_request"
	}
	eventPayload := map[string]any{
		"task_id":  msg.TaskID,
		"approval": msg.Approval,
	}
	if msg.Kind != "" {
		eventPayload["kind"] = msg.Kind
	}
	body, err := json.Marshal(chatPostMessageRequest{
		Channel: channel,
		Text:    msg.Text,
		Metadata: &metadata{
			EventType:    eventType,
			EventPayload: eventPayload,
		},
	})
	if err != nil {
		return fmt.Errorf("approvalchannel: marshal: %w", err)
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/chat.postMessage", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("approvalchannel: new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("approvalchannel: post: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("approvalchannel: chat.postMessage status %d: %s", resp.StatusCode, respBody)
	}
	// Slack signals app-level failure with {"ok":false,"error":"..."} at HTTP 200.
	var ack struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(respBody, &ack); err != nil {
		return fmt.Errorf("approvalchannel: decode ack: %w", err)
	}
	if !ack.OK {
		return fmt.Errorf("approvalchannel: chat.postMessage not ok: %s", ack.Error)
	}
	return nil
}
