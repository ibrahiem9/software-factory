package orchestrator_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
)

// fixturePath resolves a repo-relative fixture from the package directory.
func fixturePath(parts ...string) string {
	return filepath.Join(append([]string{"..", "..", "local", "fixtures"}, parts...)...)
}

func TestParseWebhook_RealGiteaFixture(t *testing.T) {
	body, err := os.ReadFile(fixturePath("gitea", "issues-labeled.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	evt, err := orch.ParseWebhook(body)
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	if evt.RepoFullName != "agent-org/demo-repo" {
		t.Errorf("RepoFullName = %q, want agent-org/demo-repo", evt.RepoFullName)
	}
	if evt.Issue.Number != 1 {
		t.Errorf("issue number = %d, want 1", evt.Issue.Number)
	}
	if evt.Issue.Title != "Add a hello endpoint" {
		t.Errorf("issue title = %q", evt.Issue.Title)
	}
	if !evt.LabelAction {
		t.Errorf("LabelAction = false, want true for action=label_updated")
	}
	// The captured payload carries the agent-go trigger label.
	if got := orch.BranchName(evt.Issue); got != "feat/1-add-a-hello-endpoint" {
		t.Errorf("derived branch = %q, want feat/1-add-a-hello-endpoint", got)
	}
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"hello":"world"}`)
	secret := "s3cr3t"
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	good := hex.EncodeToString(mac.Sum(nil))

	t.Run("valid gitea header", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Gitea-Signature", good)
		if err := orch.VerifySignature(h, body, secret); err != nil {
			t.Errorf("VerifySignature = %v, want nil", err)
		}
	})
	t.Run("valid github header", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Hub-Signature-256", "sha256="+good)
		if err := orch.VerifySignature(h, body, secret); err != nil {
			t.Errorf("VerifySignature = %v, want nil", err)
		}
	})
	t.Run("wrong signature rejected", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Gitea-Signature", hex.EncodeToString([]byte("not-the-mac-bytes-at-all-32-byteslong")[:32]))
		if err := orch.VerifySignature(h, body, secret); err == nil {
			t.Errorf("VerifySignature = nil, want mismatch error")
		}
	})
	t.Run("missing signature rejected when secret set", func(t *testing.T) {
		if err := orch.VerifySignature(http.Header{}, body, secret); err == nil {
			t.Errorf("VerifySignature = nil, want missing-signature error")
		}
	})
	t.Run("empty secret disables validation", func(t *testing.T) {
		if err := orch.VerifySignature(http.Header{}, body, ""); err != nil {
			t.Errorf("VerifySignature = %v, want nil (validation disabled)", err)
		}
	})
}
