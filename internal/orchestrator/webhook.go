package orchestrator

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// giteaWebhook is the subset of the Gitea `issues` webhook payload we parse.
// The captured shape lives at local/fixtures/gitea/issues-labeled.json. GitHub's
// `issues` payload is structurally compatible for these fields, so the same
// parser serves both providers in their respective modes.
type giteaWebhook struct {
	Action     string `json:"action"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Issue struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
}

// WebhookEvent is the provider-agnostic result of parsing a webhook body.
type WebhookEvent struct {
	RepoFullName string
	Issue        IssueRef
	// LabelAction is true when the event is a label-add of some kind
	// ("labeled" on GitHub, "label_updated" on Gitea). Non-label issue events
	// (opened, edited, closed) are ignored by the ingestion gate.
	LabelAction bool
}

// ParseWebhook decodes an `issues` webhook body into a WebhookEvent.
func ParseWebhook(body []byte) (WebhookEvent, error) {
	var w giteaWebhook
	if err := json.Unmarshal(body, &w); err != nil {
		return WebhookEvent{}, fmt.Errorf("orchestrator: decode webhook: %w", err)
	}
	labels := make([]string, 0, len(w.Issue.Labels))
	for _, l := range w.Issue.Labels {
		labels = append(labels, l.Name)
	}
	return WebhookEvent{
		RepoFullName: w.Repository.FullName,
		Issue: IssueRef{
			Number: w.Issue.Number,
			Title:  w.Issue.Title,
			Body:   w.Issue.Body,
			Labels: labels,
		},
		// Gitea emits "label_updated" for both add and remove; GitHub emits
		// "labeled". We treat either as a label event and let the trigger-label
		// presence check (in ingestion) decide whether to act.
		LabelAction: w.Action == "label_updated" || w.Action == "labeled",
	}, nil
}

// VerifySignature validates the webhook HMAC against the shared secret. It
// accepts Gitea's `X-Gitea-Signature` (raw hex of HMAC-SHA256) and GitHub's
// `X-Hub-Signature-256` ("sha256=" + hex). An empty secret disables validation
// (only for local testing; production always sets one). Returns nil on a valid
// signature.
func VerifySignature(header http.Header, body []byte, secret string) error {
	if secret == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)

	if sig := header.Get("X-Gitea-Signature"); sig != "" {
		got, err := hex.DecodeString(strings.TrimSpace(sig))
		if err != nil {
			return fmt.Errorf("orchestrator: bad X-Gitea-Signature encoding: %w", err)
		}
		if !hmac.Equal(got, want) {
			return errSignatureMismatch
		}
		return nil
	}
	if sig := header.Get("X-Hub-Signature-256"); sig != "" {
		hexSig := strings.TrimPrefix(strings.TrimSpace(sig), "sha256=")
		got, err := hex.DecodeString(hexSig)
		if err != nil {
			return fmt.Errorf("orchestrator: bad X-Hub-Signature-256 encoding: %w", err)
		}
		if !hmac.Equal(got, want) {
			return errSignatureMismatch
		}
		return nil
	}
	return errSignatureMissing
}
