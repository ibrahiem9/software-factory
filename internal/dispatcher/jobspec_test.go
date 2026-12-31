package dispatcher_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/config"
	disp "github.com/ibrahiem9/software-factory/internal/dispatcher"
)

// deploymentBaseVars mirrors the deployment-wide ${...} placeholders the
// dispatcher forwards (cmd/dispatcher passthroughVars) with YAML-valid values.
func deploymentBaseVars() map[string]string {
	return map[string]string{
		"ALLOWED_TOOLS": "Bash,Edit", "CHECK_COMMANDS": "go build ./...",
		"GIT_USER": "agent", "GIT_TOKEN_SECRET_NAME": "gitea-bot-token",
		"RUNTIME_AUTH": "host-mount", "RUNTIME_ADAPTER": "stub",
		"WORKER_MAX_CONCURRENCY": "1", "WORKER_RUN_AS_UID": "1000",
		"BLOBSTORE_BACKEND": "s3", "SECRETSTORE_BACKEND": "k8s-env",
		"GIT_PROVIDER": "gitea", "GIT_BASE_URL": "http://gitea:3000", "GIT_CLONE_BASE_URL": "",
		"GIT_WEBHOOK_SECRET": "webhook-secret", "APPROVAL_CHANNEL": "fake-slack",
		"LOG_SINK": "loki", "LOKI_URL": "http://loki:3100", "METRICS_BACKEND": "prometheus",
		"AWS_REGION": "us-east-1", "S3_BUCKET": "agent-artifacts", "S3_ENDPOINT": "http://minio:9000",
		"STUB_OUTCOME": "happy", "STUB_CHECK_FAIL_ROUNDS": "0",
	}
}

func workerTemplate(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "local", "manifests", "worker", "job.yaml"))
	if err != nil {
		t.Fatalf("read worker template: %v", err)
	}
	return b
}

func testJobContext() disp.JobContext {
	return disp.JobContext{
		JobID:        uuid.MustParse("018f0000-0000-7000-8000-000000000001"),
		TaskID:       uuid.MustParse("018f0000-0000-7000-8000-000000000002"),
		Attempt:      1,
		Branch:       "feat/1-add-a-hello-endpoint",
		IssueNumber:  1,
		RepoFullName: "agent-org/demo-repo",
		Namespace:    "agent-platform",
	}
}

func envOf(c corev1.Container, name string) (string, bool) {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

func TestRender_HostMount(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	job, err := r.Render(testJobContext())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	if job.Name != "worker-018f0000-0000-7000-8000-000000000001" {
		t.Errorf("Job name = %q", job.Name)
	}
	if job.Namespace != "agent-platform" {
		t.Errorf("namespace = %q, want agent-platform", job.Namespace)
	}
	if got := job.Spec.Template.Spec.Containers[0].Image; got != "registry/worker:dev" {
		t.Errorf("image = %q, want registry/worker:dev", got)
	}

	c := job.Spec.Template.Spec.Containers[0]
	assertEnv(t, c, "PHASE", "run")
	assertEnv(t, c, "REPO_OWNER", "agent-org")
	assertEnv(t, c, "REPO_NAME", "demo-repo")
	assertEnv(t, c, "TASK_BRANCH", "feat/1-add-a-hello-endpoint")
	assertEnv(t, c, "BASE_BRANCH", "main")
	// PROMPT is the A17 run prompt (prompts/run.md) rendered with the job's
	// issue/repo/branch context.
	if prompt, _ := envOf(c, "PROMPT"); !strings.Contains(prompt, "Issue #1") ||
		!strings.Contains(prompt, "agent-org/demo-repo") {
		t.Errorf("PROMPT = %q, want it to reference Issue #1 in agent-org/demo-repo", prompt)
	}
	if _, ok := envOf(c, "ISSUE_NUMBER"); !ok {
		t.Errorf("ISSUE_NUMBER env not set on worker container")
	}

	// host-mount keeps the copy-creds initContainer + host-claude volume.
	if len(job.Spec.Template.Spec.InitContainers) != 1 {
		t.Errorf("initContainers = %d, want 1 (host-mount)", len(job.Spec.Template.Spec.InitContainers))
	}
	if !hasVolume(job, "host-claude") {
		t.Errorf("host-mount Job missing host-claude volume")
	}
	if _, ok := envOf(c, "ANTHROPIC_API_KEY"); ok {
		t.Errorf("host-mount Job should not inject ANTHROPIC_API_KEY")
	}
}

func TestRender_PODNamespaceAndExtraEnvGuard(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	job, err := r.Render(testJobContext())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	found := false
	for _, env := range c.Env {
		if env.Name != "POD_NAMESPACE" {
			continue
		}
		found = true
		if env.Value != "" {
			t.Errorf("POD_NAMESPACE value = %q, want empty Downward API reference", env.Value)
		}
		if env.ValueFrom == nil || env.ValueFrom.FieldRef == nil || env.ValueFrom.FieldRef.FieldPath != "metadata.namespace" {
			t.Errorf("POD_NAMESPACE ValueFrom = %+v, want fieldRef metadata.namespace", env.ValueFrom)
		}
	}
	if !found {
		t.Fatal("worker container missing POD_NAMESPACE env")
	}

	jc := testJobContext()
	jc.ExtraEnv = `{"POD_NAMESPACE":"other-namespace"}`
	if _, err := r.Render(jc); err == nil || !strings.Contains(err.Error(), "POD_NAMESPACE") {
		t.Fatalf("Render with overriding extra_env error = %v, want reserved POD_NAMESPACE error", err)
	}
}

// B8c: a project pinning worker_image + check_commands gets them rendered into
// its Job, overriding the dispatcher's global WORKER_IMAGE/CHECK_COMMANDS.
func TestRender_PerProjectToolchainOverride(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev", // global default
		Base:        deploymentBaseVars(),  // CHECK_COMMANDS = "go build ./..."
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	jc := testJobContext()
	jc.WorkerImage = "worker-full-py:local"
	jc.CheckCommands = "pip install -e . ; pytest -q"

	job, err := r.Render(jc)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Image != "worker-full-py:local" {
		t.Errorf("image = %q, want the per-project worker-full-py:local", c.Image)
	}
	assertEnv(t, c, "CHECK_COMMANDS", "pip install -e . ; pytest -q")
}

// A project with an acceptance gate renders ACCEPTANCE_COMMANDS into the Job;
// with none set it renders empty (there is no global acceptance fallback).
func TestRender_AcceptanceChecks(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	// No gate configured → empty (existing projects unaffected).
	job, err := r.Render(testJobContext())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	assertEnv(t, job.Spec.Template.Spec.Containers[0], "ACCEPTANCE_COMMANDS", "")

	// Gate configured → rendered through.
	jc := testJobContext()
	jc.AcceptanceCommands = "pytest tests/test_acceptance.py -k pipeline"
	job, err = r.Render(jc)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	assertEnv(t, job.Spec.Template.Spec.Containers[0],
		"ACCEPTANCE_COMMANDS", "pytest tests/test_acceptance.py -k pipeline")
}

// With no per-project overrides set, the Job uses the dispatcher's global
// WORKER_IMAGE and CHECK_COMMANDS (existing Go projects are unaffected).
func TestRender_FallsBackToGlobalToolchain(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	job, err := r.Render(testJobContext()) // no WorkerImage/CheckCommands
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Image != "registry/worker:dev" {
		t.Errorf("image = %q, want the global registry/worker:dev", c.Image)
	}
	assertEnv(t, c, "CHECK_COMMANDS", "go build ./...")
}

// B5 PR gate: REQUIRE_PR_APPROVAL resolves to the project override when set,
// else the dispatcher's global default; always rendered as "true"/"false".
func TestRender_RequirePRApproval(t *testing.T) {
	yes := sql.NullBool{Bool: true, Valid: true}
	no := sql.NullBool{Bool: false, Valid: true}
	unset := sql.NullBool{}

	cases := []struct {
		name     string
		global   bool
		override sql.NullBool
		want     string
	}{
		{"global off, no override", false, unset, "false"},
		{"global on, no override", true, unset, "true"},
		{"override true beats global off", false, yes, "true"},
		{"override false beats global on", true, no, "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &disp.Renderer{
				Template:                workerTemplate(t),
				WorkerImage:             "registry/worker:dev",
				Base:                    deploymentBaseVars(),
				RuntimeAuth:             config.RuntimeAuthHostMount,
				GlobalRequirePRApproval: tc.global,
			}
			jc := testJobContext()
			jc.RequirePRApproval = tc.override
			job, err := r.Render(jc)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			assertEnv(t, job.Spec.Template.Spec.Containers[0], "REQUIRE_PR_APPROVAL", tc.want)
		})
	}
}

// Verify-gate engine (PR-H1): a kind="verify" job renders JOB_MODE=verify +
// VERIFY_COMMAND, and the opaque extra_env is injected as env on the worker
// container. A normal job renders JOB_MODE=run with no verify command.
func TestRender_VerifyJobAndExtraEnv(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthHostMount,
	}

	// Default (run) job: JOB_MODE=run, no verify command.
	job, err := r.Render(testJobContext())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	assertEnv(t, c, "JOB_MODE", "run")
	assertEnv(t, c, "VERIFY_COMMAND", "")

	// Verify job with extra_env.
	jc := testJobContext()
	jc.Kind = "verify"
	jc.VerifyCommand = "pytest -m live -q"
	jc.ExtraEnv = `{"BROWSER_CDP_URL":"http://host.k3d.internal:9222","FOO":"bar"}`
	job, err = r.Render(jc)
	if err != nil {
		t.Fatalf("Render verify: %v", err)
	}
	c = job.Spec.Template.Spec.Containers[0]
	assertEnv(t, c, "JOB_MODE", "verify")
	assertEnv(t, c, "VERIFY_COMMAND", "pytest -m live -q")
	// extra_env keys are appended verbatim (harness never interprets them).
	assertEnv(t, c, "BROWSER_CDP_URL", "http://host.k3d.internal:9222")
	assertEnv(t, c, "FOO", "bar")
}

func TestRenderReviewJob(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthAPIKey,
	}
	jc := testJobContext()
	jc.Kind = "review"
	jc.ReviewRound = 2
	jc.MinReviewConfidence = 0.9
	job, err := r.Render(jc)
	if err != nil {
		t.Fatalf("Render review: %v", err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	assertEnv(t, c, "JOB_MODE", "review")
	assertEnv(t, c, "REVIEW_ROUND", "2")
	assertEnv(t, c, "REVIEW_MIN_CONFIDENCE", "0.9")
	found := false
	for _, env := range c.Env {
		if env.Name == "REVIEW_GIT_TOKEN" && env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			found = env.ValueFrom.SecretKeyRef.Name == "reviewer-git-token" && env.ValueFrom.SecretKeyRef.Optional != nil && *env.ValueFrom.SecretKeyRef.Optional
		}
	}
	if !found {
		t.Fatal("review job missing optional reviewer-git-token secret reference")
	}

	jc.MinReviewConfidence = 0
	job, err = r.Render(jc)
	if err != nil {
		t.Fatal(err)
	}
	assertEnv(t, job.Spec.Template.Spec.Containers[0], "REVIEW_MIN_CONFIDENCE", "0.8")
}

// A malformed extra_env fails the render (fail closed) rather than silently
// dropping the env the Job needs.
func TestRender_MalformedExtraEnvFailsClosed(t *testing.T) {
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        deploymentBaseVars(),
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	jc := testJobContext()
	jc.ExtraEnv = `{not json`
	if _, err := r.Render(jc); err == nil || !strings.Contains(err.Error(), "extra_env") {
		t.Fatalf("Render err = %v, want a parse error naming extra_env", err)
	}
}

func TestRender_APIKeyStripsHostMount(t *testing.T) {
	base := deploymentBaseVars()
	base["RUNTIME_AUTH"] = "apikey"
	base["WORKER_RUN_AS_UID"] = "0"
	r := &disp.Renderer{
		Template:            workerTemplate(t),
		WorkerImage:         "registry/worker:dev",
		Base:                base,
		RuntimeAuth:         config.RuntimeAuthAPIKey,
		AnthropicSecretName: "anthropic-api-key",
	}
	job, err := r.Render(testJobContext())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	if len(job.Spec.Template.Spec.InitContainers) != 0 {
		t.Errorf("initContainers = %d, want 0 (apikey strips host-mount)", len(job.Spec.Template.Spec.InitContainers))
	}
	if hasVolume(job, "host-claude") || hasVolume(job, "creds") {
		t.Errorf("apikey Job should drop host-claude + creds volumes")
	}
	c := job.Spec.Template.Spec.Containers[0]
	for _, m := range c.VolumeMounts {
		if m.Name == "creds" {
			t.Errorf("apikey Job worker should not mount creds")
		}
	}
	if !hasSecretEnv(c, "ANTHROPIC_API_KEY", "anthropic-api-key") {
		t.Errorf("apikey Job should inject ANTHROPIC_API_KEY from the secret")
	}
}

func TestRender_MissingVarFailsClosed(t *testing.T) {
	base := deploymentBaseVars()
	delete(base, "AWS_REGION") // drop a required deployment-wide var
	r := &disp.Renderer{
		Template:    workerTemplate(t),
		WorkerImage: "registry/worker:dev",
		Base:        base,
		RuntimeAuth: config.RuntimeAuthHostMount,
	}
	_, err := r.Render(testJobContext())
	if err == nil || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Fatalf("Render err = %v, want an unset-template-var error naming AWS_REGION", err)
	}
}

func assertEnv(t *testing.T, c corev1.Container, name, want string) {
	t.Helper()
	got, ok := envOf(c, name)
	if !ok {
		t.Errorf("env %s missing", name)
		return
	}
	if got != want {
		t.Errorf("env %s = %q, want %q", name, got, want)
	}
}

func hasVolume(job *batchv1.Job, name string) bool {
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.Name == name {
			return true
		}
	}
	return false
}

func hasSecretEnv(c corev1.Container, name, secret string) bool {
	for _, e := range c.Env {
		if e.Name == name && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			return e.ValueFrom.SecretKeyRef.Name == secret
		}
	}
	return false
}
