package intake

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Manifest is the fixed factory/v1 operator contract. No omitted field grants
// a capability or an unlimited budget.
type Manifest struct {
	APIVersion              string   `yaml:"api_version"`
	ProjectKey              string   `yaml:"project_key"`
	Version                 int      `yaml:"version"`
	OwnerOrg                string   `yaml:"owner_org"`
	Repo                    string   `yaml:"repo"`
	ExistingRepoID          int64    `yaml:"existing_repo_id"`
	Namespace               string   `yaml:"namespace"`
	ArtifactSHA256          string   `yaml:"artifact_sha256"`
	Deliverable             string   `yaml:"deliverable"`
	Audience                string   `yaml:"audience"`
	AcceptanceCriteria      []string `yaml:"acceptance_criteria"`
	RunBudgetUSD            float64  `yaml:"run_budget_usd"`
	DailyBudgetUSD          float64  `yaml:"daily_budget_usd"`
	MaxConcurrentJobs       int      `yaml:"max_concurrent_jobs"`
	Profiles                []string `yaml:"profiles"`
	WorkerImage             string   `yaml:"worker_image"`
	CheckCommands           []string `yaml:"check_commands"`
	AcceptanceCommands      []string `yaml:"acceptance_commands"`
	PreviewTarget           string   `yaml:"preview_target"`
	PlanApprover            string   `yaml:"plan_approver"`
	FinalReviewer           string   `yaml:"final_reviewer"`
	MilestoneReviews        []string `yaml:"milestone_reviews"`
	KnownDependencies       []string `yaml:"known_dependencies"`
	ExternalResourceChecks  []string `yaml:"external_resource_checks"`
	ProductionChangeRequest string   `yaml:"production_change_request"`
}

var (
	keyPattern       = regexp.MustCompile(`^[a-z][a-z0-9-]{1,48}[a-z0-9]$`)
	orgPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repoPattern      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	namespacePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,61}[a-z0-9]$`)
	shaPattern       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	identityPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{1,127}$`)
	imagePattern     = regexp.MustCompile(`^[A-Za-z0-9./:_-]+@sha256:[a-f0-9]{64}$`)
)

type Policy struct {
	MaxConcurrentJobs     int
	AllowedImages         map[string]bool
	AllowedProfiles       map[string]bool
	AllowedPreviewTargets map[string]bool
	AllowedReviewers      map[string]bool
}

func Decode(raw []byte, artifact []byte, p Policy) (Manifest, string, error) {
	var m Manifest
	if len(raw) == 0 || len(raw) > 1<<20 || len(artifact) == 0 || len(artifact) > 32<<20 {
		return m, "", errors.New("manifest or artifact size outside allowed range")
	}
	d := yaml.NewDecoder(bytes.NewReader(raw))
	d.KnownFields(true)
	if err := d.Decode(&m); err != nil {
		return m, "", fmt.Errorf("decode manifest: %w", err)
	}
	var trailing any
	if err := d.Decode(&trailing); err == nil {
		return m, "", errors.New("multiple YAML documents are not allowed")
	} else if !errors.Is(err, io.EOF) {
		return m, "", fmt.Errorf("decode trailing YAML: %w", err)
	}
	if err := m.Validate(p); err != nil {
		return m, "", err
	}
	sum := sha256.Sum256(artifact)
	if hex.EncodeToString(sum[:]) != m.ArtifactSHA256 {
		return m, "", errors.New("artifact_sha256 does not match artifact bytes")
	}
	manifestSum := sha256.Sum256(raw)
	return m, hex.EncodeToString(manifestSum[:]), nil
}

func (m Manifest) Validate(p Policy) error {
	if m.APIVersion != "factory/v1" || !keyPattern.MatchString(m.ProjectKey) || m.Version < 1 || !orgPattern.MatchString(m.OwnerOrg) || !repoPattern.MatchString(strings.TrimPrefix(m.Repo, m.OwnerOrg+"/")) || m.Repo != m.OwnerOrg+"/"+strings.TrimPrefix(m.Repo, m.OwnerOrg+"/") || strings.Contains(strings.TrimPrefix(m.Repo, m.OwnerOrg+"/"), "/") || !namespacePattern.MatchString(m.Namespace) || m.Namespace != "factory-"+m.ProjectKey || !shaPattern.MatchString(m.ArtifactSHA256) {
		return errors.New("invalid factory/v1 identity, repository, namespace, or artifact digest")
	}
	if strings.TrimSpace(m.Deliverable) == "" || strings.TrimSpace(m.Audience) == "" || len(m.AcceptanceCriteria) == 0 || !identityPattern.MatchString(m.PlanApprover) || !identityPattern.MatchString(m.FinalReviewer) || m.PlanApprover == m.FinalReviewer {
		return errors.New("deliverable, audience, and distinct valid reviewer identities are required")
	}
	if !p.AllowedReviewers[m.PlanApprover] || !p.AllowedReviewers[m.FinalReviewer] {
		return errors.New("plan approver or final reviewer is not an allowed identity")
	}
	for _, criterion := range m.AcceptanceCriteria {
		if strings.TrimSpace(criterion) == "" {
			return errors.New("acceptance criteria cannot be empty")
		}
	}
	if m.ExistingRepoID < 0 {
		return errors.New("existing_repo_id must be positive when present")
	}
	validMoney := func(v float64) bool {
		return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v <= 1000000 && math.Abs(v*100-math.Round(v*100)) < 1e-7
	}
	if !validMoney(m.RunBudgetUSD) || !validMoney(m.DailyBudgetUSD) || m.DailyBudgetUSD > m.RunBudgetUSD {
		return errors.New("run and daily budgets must be positive USD amounts with at most two decimals; daily cannot exceed run")
	}
	if p.MaxConcurrentJobs < 1 || m.MaxConcurrentJobs < 1 || m.MaxConcurrentJobs > p.MaxConcurrentJobs {
		return errors.New("max_concurrent_jobs exceeds platform policy")
	}
	if !p.AllowedPreviewTargets[m.PreviewTarget] {
		return errors.New("preview_target is not allowed")
	}
	for _, profile := range m.Profiles {
		if !p.AllowedProfiles[profile] {
			return fmt.Errorf("profile %q is not allowed", profile)
		}
	}
	if m.WorkerImage != "" && (!imagePattern.MatchString(m.WorkerImage) || !p.AllowedImages[m.WorkerImage]) {
		return errors.New("worker_image must be an allowed immutable digest")
	}
	for _, cmd := range append(append([]string{}, m.CheckCommands...), m.AcceptanceCommands...) {
		if strings.TrimSpace(cmd) == "" || strings.ContainsAny(cmd, "\n\r;&|`$<>()\\") {
			return errors.New("command contains shell syntax or is empty")
		}
	}
	for _, reviewer := range m.MilestoneReviews {
		if !identityPattern.MatchString(reviewer) || !p.AllowedReviewers[reviewer] {
			return errors.New("invalid milestone reviewer")
		}
	}
	return nil
}
