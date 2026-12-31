package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func TestConfigureReviewArchive(t *testing.T) {
	t.Setenv("FACTORY_REVIEW_GITHUB_TOKEN", "")
	t.Setenv("FACTORY_REVIEW_TOKEN", "")
	t.Setenv("FACTORY_REVIEW_POLICY_FILE", "")
	t.Setenv("FACTORY_OPERATOR_ID", "")
	srv := &orchestrator.Server{}
	if err := configureReviewArchive(srv, nil); err != nil || srv.FactoryReview != nil {
		t.Fatalf("disabled: %v", err)
	}
	t.Setenv("FACTORY_REVIEW_GITHUB_TOKEN", "read-secret")
	if err := configureReviewArchive(srv, nil); err == nil {
		t.Fatal("provider without archive accepted")
	}
	t.Setenv("FACTORY_REVIEW_GITHUB_TOKEN", "")
	t.Setenv("FACTORY_REVIEW_TOKEN", "operator-secret")
	if err := configureReviewArchive(srv, nil); err == nil {
		t.Fatal("partial config accepted")
	}
	t.Setenv("FACTORY_OPERATOR_ID", "operator")
	t.Setenv("FACTORY_REVIEW_POLICY_FILE", filepath.Join(t.TempDir(), "missing"))
	if err := configureReviewArchive(srv, nil); err == nil {
		t.Fatal("missing policy accepted")
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	t.Setenv("FACTORY_REVIEW_POLICY_FILE", path)
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := configureReviewArchive(srv, nil); err == nil {
		t.Fatal("invalid policy accepted")
	}
	rounds := 2
	p := reviewpolicy.Policy{RequiredGitHubReviewers: []int64{11}, RequiredGitHubChecks: []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}, AllowedBases: []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}, Revision: "operator-v1", RequiredChecks: []reviewpolicy.CheckID{{Phase: "checks", Name: "test"}, {Phase: "acceptance", Name: "scenario"}}, MinimumConfidence: .9, MaxEvidenceAge: time.Minute, MaxCorrectionRounds: &rounds, MaxReviewRounds: 2}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = configureReviewArchive(srv, nil); err != nil || srv.FactoryReview == nil {
		t.Fatalf("valid config: %v", err)
	}
	t.Setenv("FACTORY_REVIEW_GITHUB_TOKEN", "read-secret")
	if err = configureReviewArchive(srv, nil); err != nil {
		t.Fatalf("provider config: %v", err)
	}
}
