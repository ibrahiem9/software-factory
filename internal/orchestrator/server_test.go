package orchestrator_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	orch "github.com/ibrahiem9/software-factory/internal/orchestrator"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newIngestor(t *testing.T) (*orch.Ingestor, *fakeStore, orch.Project) {
	t.Helper()
	fs := newFakeStore()
	proj := orch.Project{ID: uuid.New(), RepoFullName: "agent-org/demo-repo", Namespace: "agent-platform", TriggerLabel: orch.DefaultTriggerLabel}
	fs.projects[proj.RepoFullName] = proj
	return &orch.Ingestor{Store: fs, Log: discardLogger()}, fs, proj
}

func TestIngest_LabelGate(t *testing.T) {
	in, fs, _ := newIngestor(t)
	ctx := context.Background()

	// No trigger label → gated out, not created, no audit.
	res, err := in.Ingest(ctx, "agent-org/demo-repo", orch.IssueRef{Number: 1, Title: "Q: how do I X?"}, false)
	if err != nil {
		t.Fatalf("ingest (no label): %v", err)
	}
	if res.Created {
		t.Errorf("created = true for un-labeled issue, want false")
	}
	if len(fs.audits) != 0 {
		t.Errorf("audits = %d, want 0 for gated-out issue", len(fs.audits))
	}

	// With the trigger label → created + audited.
	res, err = in.Ingest(ctx, "agent-org/demo-repo", orch.IssueRef{Number: 2, Title: "Add X", Labels: []string{"agent-go"}}, false)
	if err != nil {
		t.Fatalf("ingest (labeled): %v", err)
	}
	if !res.Created || res.Branch != "feat/2-add-x" {
		t.Errorf("ingest labeled = %+v, want created with branch feat/2-add-x", res)
	}
	if len(fs.audits) != 1 || fs.audits[0].action != "task_ingested" {
		t.Errorf("audits = %+v, want one task_ingested", fs.audits)
	}
}

func TestIngest_AllOpenIssuesTriggerAllowsUnlabeledIssue(t *testing.T) {
	in, fs, proj := newIngestor(t)
	proj.TriggerLabel = orch.AllOpenIssuesTriggerLabel
	fs.projects[proj.RepoFullName] = proj

	res, err := in.Ingest(context.Background(), proj.RepoFullName, orch.IssueRef{
		Number: 11,
		Title:  "Issue without labels",
	}, false)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if !res.Created || fs.jobs != 1 {
		t.Errorf("ingest = %+v, jobs = %d, want created", res, fs.jobs)
	}
}

func TestIngest_IdempotentAndForce(t *testing.T) {
	in, fs, _ := newIngestor(t)
	ctx := context.Background()
	issue := orch.IssueRef{Number: 7, Title: "Add Y", Labels: []string{"agent-go"}}

	first, _ := in.Ingest(ctx, "agent-org/demo-repo", issue, false)
	if !first.Created {
		t.Fatalf("first ingest not created")
	}
	// Redelivery without force → not created (idempotent), same task.
	second, _ := in.Ingest(ctx, "agent-org/demo-repo", issue, false)
	if second.Created {
		t.Errorf("redelivery created = true, want false")
	}
	if second.TaskID != first.TaskID {
		t.Errorf("redelivery task id = %v, want %v", second.TaskID, first.TaskID)
	}
	// Force re-run → created (new job) on the same task.
	forced, _ := in.Ingest(ctx, "agent-org/demo-repo", issue, true)
	if !forced.Created || forced.TaskID != first.TaskID {
		t.Errorf("force re-run = %+v, want created on same task %v", forced, first.TaskID)
	}
	if fs.jobs != 2 {
		t.Errorf("jobs created = %d, want 2 (initial + force)", fs.jobs)
	}
}

func TestIngest_ProjectNotFound(t *testing.T) {
	in, _, _ := newIngestor(t)
	_, err := in.Ingest(context.Background(), "nobody/unknown", orch.IssueRef{Number: 1, Labels: []string{"agent-go"}}, false)
	if err == nil || err.Error() != orch.ErrProjectNotFound.Error() {
		t.Errorf("err = %v, want ErrProjectNotFound", err)
	}
}

func sign(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestServer_Webhook(t *testing.T) {
	in, fs, _ := newIngestor(t)
	secret := "hook-secret"
	srv := httptest.NewServer((&orch.Server{Ingestor: in, WebhookSecret: secret, Log: discardLogger()}).Handler())
	defer srv.Close()

	body, err := os.ReadFile(fixturePath("gitea", "issues-labeled.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	post := func(t *testing.T, b []byte, sig string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/git/webhook", strings.NewReader(string(b)))
		if sig != "" {
			req.Header.Set("X-Gitea-Signature", sig)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		return resp
	}

	t.Run("bad signature → 401", func(t *testing.T) {
		resp := post(t, body, sign(body, "wrong-secret"))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("valid → 201 created", func(t *testing.T) {
		resp := post(t, body, sign(body, secret))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d, want 201", resp.StatusCode)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if out["created"] != true || out["branch"] != "feat/1-add-a-hello-endpoint" {
			t.Errorf("response = %v, want created with derived branch", out)
		}
	})

	t.Run("unknown repo → 200 ignored", func(t *testing.T) {
		fs.projectErr = nil
		other := []byte(`{"action":"label_updated","repository":{"full_name":"x/y"},"issue":{"number":1,"title":"t","labels":[{"name":"agent-go"}]}}`)
		resp := post(t, other, sign(other, secret))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200 (ignored)", resp.StatusCode)
		}
	})
}

func TestServer_ManualTask(t *testing.T) {
	in, _, _ := newIngestor(t)
	srv := httptest.NewServer((&orch.Server{Ingestor: in, Log: discardLogger()}).Handler())
	defer srv.Close()

	reqBody := `{"repo":"agent-org/demo-repo","issue_number":99,"title":"Manual task","labels":["bug"]}`
	resp, err := http.Post(srv.URL+"/tasks", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("post /tasks: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	// "bug" label → fix/ prefix, and the manual override bypasses the label gate.
	if out["branch"] != "fix/99-manual-task" {
		t.Errorf("branch = %v, want fix/99-manual-task", out["branch"])
	}
}
