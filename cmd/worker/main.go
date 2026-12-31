// Command worker runs one task end-to-end: the single Claude Code session plus
// the deterministic wrapper around it (rev 21 — master-plan §"Self-correction
// loop"). It loads the seam config, opens Postgres + the BlobStore +
// GitProvider, runs the agent, runs the required checks, feeds failures back
// into the same session via --resume (≤2 rounds), and on green commits the
// task branch, writes a run artifact, and opens the PR. The job/task identity,
// checkout path, and DATABASE_URL are injected by the dispatcher (A13) via the
// worker Job env; see local/manifests/worker/job.yaml.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ibrahiem9/software-factory-public/internal/blobstore"
	"github.com/ibrahiem9/software-factory-public/internal/config"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/metrics"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
	"github.com/ibrahiem9/software-factory-public/internal/stub_side_effects"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
	"github.com/ibrahiem9/software-factory-public/prompts"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "worker: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	if os.Getenv("FACTORY_SMOKE_BROKER_URL") != "" || os.Getenv("FACTORY_SMOKE_GRANT") != "" || os.Getenv("FACTORY_SMOKE_SCOPE") != "" {
		return runFactorySmoke(context.Background(), os.Getenv("FACTORY_SMOKE_BROKER_URL"), os.Getenv("FACTORY_SMOKE_GRANT"), os.Getenv("FACTORY_SMOKE_SCOPE"), time.Second)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// Prometheus instrumentation seam (A18). The worker is a short-lived Job;
	// when METRICS_BACKEND=prometheus we serve /metrics for the duration of the
	// run so the kube-prometheus-stack `full` profile PodMonitor can scrape it
	// (Info=1 makes the target read `up` immediately; the run-outcome series are
	// set before the process exits). The server is torn down when run returns.
	var wMetrics *metrics.Worker
	if cfg.MetricsBackend == config.MetricsPrometheus {
		wMetrics = metrics.NewWorker()
		mctx, mcancel := context.WithCancel(context.Background())
		defer mcancel()
		go metrics.Serve(mctx, orDefault(os.Getenv("METRICS_LISTEN_ADDR"), metrics.DefaultListenAddr), nil)
	}

	// Job/task identity + DB DSN injected by the dispatcher.
	jobID, err := envUUID("JOB_ID")
	if err != nil {
		return err
	}
	taskID, err := envUUID("TASK_ID")
	if err != nil {
		return err
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return fmt.Errorf("open postgres: %w", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	epoch, err := dispatchEpoch(os.Getenv("FACTORY_STOP_EPOCH"))
	if err != nil {
		return err
	}
	ctx, err = safetycontext.Pin(ctx, &safety.PGStore{DB: db})
	if err != nil {
		return err
	}
	ctx, checkAction, stopGuard, err := worker.GuardEpoch(ctx, &safety.PGStore{DB: db}, epoch, time.Second)
	if err != nil {
		return err
	}
	defer stopGuard()
	store := worker.NewPGStore(db, epoch)

	// Verification-gate Job (JOB_MODE=verify): a deterministic run that clones the
	// task branch and runs VERIFY_COMMAND only — no agent, no side effects, no PR.
	// It reports verify_passed / verify_failed. This is the in-cluster half of the
	// generic external-resource verification gate; the command and any extra_env
	// (e.g. a human-provisioned resource endpoint, injected by the dispatcher) are
	// project config the harness never interprets.
	if os.Getenv("JOB_MODE") == "verify" {
		return runVerify(ctx, cfg, store, wMetrics, jobID, checkAction)
	}
	if os.Getenv("JOB_MODE") == "review" {
		return runReview(ctx, cfg, store, wMetrics, jobID, taskID, checkAction)
	}

	// BlobStore + GitProvider seams for the run-side-effects step.
	blob, err := blobstore.NewFromConfig(ctx, cfg)
	if err != nil {
		return err
	}
	gitToken := os.Getenv("GIT_TOKEN")
	prov, err := buildGitProvider(cfg, gitToken)
	if err != nil {
		return err
	}

	sideEffects := &stub_side_effects.SideEffects{
		Blob:        blob,
		Git:         prov,
		GitUser:     orDefault(os.Getenv("GIT_USER"), "agent"),
		GitToken:    gitToken,
		CheckAction: checkAction,
	}

	checks, err := buildCheckRunner(cfg, checkAction)
	if err != nil {
		return err
	}

	branch := os.Getenv("TASK_BRANCH")
	owner := os.Getenv("REPO_OWNER")
	repoName := os.Getenv("REPO_NAME")
	// These have no sensible default and drive a real commit/push/PR, so fail
	// fast at startup rather than after side effects have already run.
	if branch == "" || owner == "" || repoName == "" {
		return errors.New("TASK_BRANCH, REPO_OWNER, and REPO_NAME are all required")
	}

	workDir := orDefault(os.Getenv("WORKDIR"), ".")
	baseBranch := orDefault(os.Getenv("BASE_BRANCH"), "main")
	gitUser := orDefault(os.Getenv("GIT_USER"), "agent")
	// Clone the task repo + check out the task branch before any side effects.
	// A clone failure is genuine infra — surface it so the dispatcher can retry.
	if err := worker.EnsureCheckout(ctx, worker.CheckoutOptions{
		CheckAction: checkAction,
		WorkDir:     workDir,
		GitBaseURL:  cfg.GitCloneBaseURL, // git host (github.com), not the API host (api.github.com)
		Owner:       owner,
		Repo:        repoName,
		Branch:      branch,
		BaseBranch:  baseBranch,
		GitUser:     gitUser,
		GitToken:    gitToken,
	}); err != nil {
		wMetrics.RunFinished(string(worker.TaskInfraError), 0)
		if ferr := store.FinishJob(ctx, jobID, worker.JobStatusForState(worker.TaskInfraError), worker.TaskInfraError); ferr != nil {
			fmt.Fprintf(os.Stderr, "worker: recording infra_error outcome: %v\n", ferr)
		}
		return fmt.Errorf("ensure checkout: %w", err)
	}

	topts := worker.TaskOptions{
		Run: worker.Options{
			CheckAction:  checkAction,
			JobID:        jobID,
			TaskID:       taskID,
			Adapter:      cfg.RuntimeAdapter,
			Prompt:       runPrompt(ctx, cfg, prov, store, taskID, owner, repoName, branch, baseBranch),
			AllowedTools: os.Getenv("ALLOWED_TOOLS"),
			// Run the agent in the checkout (where the checks also run); without
			// this the agent lands in the container WORKDIR, not the repo.
			WorkDir: workDir,
		},
		FixPrompt: prompts.RenderFix,
		SideEffect: worker.SideEffectInput{
			TaskID:        taskID,
			WorkDir:       workDir,
			Owner:         owner,
			Repo:          repoName,
			Branch:        branch,
			BaseBranch:    baseBranch,
			CommitMessage: orDefault(os.Getenv("COMMIT_MESSAGE"), "agent-harness: automated run"),
			PRTitle:       orDefault(os.Getenv("PR_TITLE"), "agent-harness: "+branch),
			PRBody:        os.Getenv("PR_BODY"),
			// Hold the PR behind a gate when the project requires it. Two gates
			// compose: an external-resource verify step (VERIFY_COMMAND set) runs
			// first, then PR-approval (B5). Either one means "push the branch but
			// don't open the PR" (GateBeforePR); VerifyBeforePR picks which parked
			// state the worker reports. Default (neither) → PR opens inline.
			GateBeforePR:   os.Getenv("VERIFY_COMMAND") != "" || parseBoolDefault("REQUIRE_PR_APPROVAL", false),
			VerifyBeforePR: os.Getenv("VERIFY_COMMAND") != "",
			Artifact:       runArtifact(taskID, branch, cfg),
			ArtifactKey:    blobstore.PrefixArtifacts + taskID.String() + "/run.json",
		},
	}

	out, err := worker.RunTask(ctx, topts, worker.TaskDeps{
		Store:       store,
		Checks:      checks,
		SideEffects: sideEffects,
	})
	if cause := context.Cause(ctx); cause != nil {
		// Fleet stop owns quarantine. Do not overwrite it with a retryable
		// infra_error or a completed outcome from a cancelled stale worker.
		return cause
	}
	if err != nil {
		// A non-nil error from RunTask is usually a genuine infrastructure
		// failure (couldn't run the session, a check couldn't exec, a clone/push
		// error) → infra_error, which the dispatcher may re-create once. But
		// RunTask may have already reached a terminal state before the error
		// (e.g. the PR opened, then a best-effort artifact write failed); honor
		// that state so a completed task is not re-run as an infra_error. Only an
		// error with no terminal state is a genuine infra failure to retry.
		state := out.State
		if state == "" {
			state = worker.TaskInfraError
		}
		wMetrics.RunFinished(string(state), out.FixRounds)
		if ferr := store.FinishJob(ctx, jobID, worker.JobStatusForState(state), state); ferr != nil {
			fmt.Fprintf(os.Stderr, "worker: recording %s outcome: %v\n", state, ferr)
		}
		return err
	}

	wMetrics.RunFinished(string(out.State), out.FixRounds)

	// Record the job's terminal outcome. The orchestrator's reconcile loop reads
	// jobs.result_code to drive the task lifecycle; the worker is authoritative
	// for what it observed.
	if err := store.FinishJob(ctx, jobID, worker.JobStatusForState(out.State), out.State); err != nil {
		return err
	}

	// Emit the outcome for the pod log. The orchestrator maps the task state to
	// the task lifecycle (A13); the worker reports what it observed. Single-line
	// JSON (no indent) so the log pipeline (A16) ships it as one record and the
	// §4.1 Loki assertion can extract task_id with `| json`.
	enc := json.NewEncoder(os.Stdout)
	payload := map[string]any{
		"component":         "worker",
		"task_id":           taskID.String(),
		"job_id":            jobID.String(),
		"task_state":        out.State,
		"fix_rounds":        out.FixRounds,
		"session_id":        out.Session.SessionID,
		"claude_session_id": out.Session.ClaudeSessionID,
		"end_reason":        out.Session.EndReason,
		"halted":            out.Session.Halted,
		"rate_limited":      out.Session.RateLimited,
	}
	if out.SideEffect != nil {
		payload["commit_sha"] = out.SideEffect.CommitSHA
		payload["artifact_uri"] = out.SideEffect.ArtifactURI
		payload["pr_number"] = out.SideEffect.PRNumber
		payload["pr_url"] = out.SideEffect.PRURL
		payload["pr_gated"] = out.SideEffect.Gated
	}
	_ = enc.Encode(payload)
	return nil
}

// runVerify executes a verification-gate Job (JOB_MODE=verify): clone the task
// branch, run VERIFY_COMMAND against it, and report verify_passed/verify_failed.
// No agent, no side effects, no PR. A clone or exec failure is infra_error (the
// dispatcher may retry); a command that ran-and-failed is verify_failed (human
// triage). The project's extra_env is already on this process's environment
// (the dispatcher injected it), so VERIFY_COMMAND sees the provisioned resource.
func runVerify(ctx context.Context, cfg *config.Config, store *worker.PGStore, wMetrics *metrics.Worker, jobID uuid.UUID, checkAction func(context.Context) error) error {
	finish := func(state string) error {
		if err := checkAction(ctx); err != nil {
			return err
		}
		wMetrics.RunFinished(state, 0)
		if err := store.FinishJob(ctx, jobID, worker.JobStatusForState(state), state); err != nil {
			fmt.Fprintf(os.Stderr, "worker: recording %s outcome: %v\n", state, err)
			return err
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"component": "worker", "job_mode": "verify", "job_id": jobID.String(), "task_state": state,
		})
		return nil
	}

	branch := os.Getenv("TASK_BRANCH")
	owner := os.Getenv("REPO_OWNER")
	repoName := os.Getenv("REPO_NAME")
	if branch == "" || owner == "" || repoName == "" {
		return errors.New("TASK_BRANCH, REPO_OWNER, and REPO_NAME are all required")
	}
	cmds := parseCheckCommands(os.Getenv("VERIFY_COMMAND"))
	if len(cmds) == 0 {
		// A verify Job with no command is a misconfiguration — surface it as infra
		// (a fixable failure) rather than silently passing.
		fmt.Fprintln(os.Stderr, "worker: verify mode but VERIFY_COMMAND is empty")
		_ = finish(worker.TaskInfraError)
		return errors.New("worker: VERIFY_COMMAND is required in verify mode")
	}

	workDir := orDefault(os.Getenv("WORKDIR"), ".")
	if err := worker.EnsureCheckout(ctx, worker.CheckoutOptions{
		CheckAction: checkAction,
		WorkDir:     workDir,
		GitBaseURL:  cfg.GitCloneBaseURL,
		Owner:       owner,
		Repo:        repoName,
		Branch:      branch,
		BaseBranch:  orDefault(os.Getenv("BASE_BRANCH"), "main"),
		GitUser:     orDefault(os.Getenv("GIT_USER"), "agent"),
		GitToken:    os.Getenv("GIT_TOKEN"),
	}); err != nil {
		_ = finish(worker.TaskInfraError)
		return fmt.Errorf("verify: ensure checkout: %w", err)
	}

	res, err := (&worker.ExecCheckRunner{CheckAction: checkAction, Dir: workDir, Commands: cmds, Label: "verify"}).RunChecks(ctx)
	if err != nil {
		// Couldn't execute the command at all — infra, not a verification verdict.
		_ = finish(worker.TaskInfraError)
		return fmt.Errorf("verify: run command: %w", err)
	}
	if !res.Passed {
		return finish(worker.TaskVerifyFailed)
	}
	return finish(worker.TaskVerifyPassed)
}

// buildGitProvider selects the GitProvider impl from config. Gitea is local
// mode; GitHub (B8a) points the same harness at a real repo via a PAT. Both
// take the same token (branch push + API auth); GitHub defaults its base URL to
// api.github.com when GIT_BASE_URL is empty.
func buildGitProvider(cfg *config.Config, token string) (gitprovider.Provider, error) {
	switch cfg.GitProvider {
	case config.GitProviderGitea:
		if token == "" {
			return nil, errors.New("GIT_TOKEN is required when GIT_PROVIDER=gitea (branch push + PR auth)")
		}
		return gitprovider.NewGitea(cfg.GitBaseURL, token, nil), nil
	case config.GitProviderGitHub:
		if token == "" {
			return nil, errors.New("GIT_TOKEN is required when GIT_PROVIDER=github (PAT for branch push + PR/issue API)")
		}
		return gitprovider.NewGitHub(cfg.GitBaseURL, token, nil), nil
	default:
		return nil, fmt.Errorf("worker: GIT_PROVIDER %q not supported", cfg.GitProvider)
	}
}

// buildCheckRunner picks the deterministic-check runner: the fail-then-pass
// stub for the no-op model (smoke), or the exec runner for real model runtimes
// (claude / codex).
func buildCheckRunner(cfg *config.Config, checkAction func(context.Context) error) (worker.CheckRunner, error) {
	switch cfg.RuntimeAdapter {
	case config.RuntimeAdapterStub:
		failRounds, err := parseIntDefault("STUB_CHECK_FAIL_ROUNDS", 0)
		if err != nil {
			return nil, err
		}
		return &worker.FailThenPassCheckRunner{FailRounds: failRounds}, nil
	case config.RuntimeAdapterClaude, config.RuntimeAdapterCodex:
		dir := orDefault(os.Getenv("WORKDIR"), ".")
		checks := &worker.ExecCheckRunner{
			CheckAction: checkAction,
			Dir:         dir,
			Commands:    parseCheckCommands(os.Getenv("CHECK_COMMANDS")),
			Label:       "checks",
		}
		// The acceptance gate (projects.acceptance_checks) runs AFTER the
		// project's own checks pass — a human-defined reality check the agent
		// can't satisfy by editing its own tests. Empty means no gate.
		acceptance := parseCheckCommands(os.Getenv("ACCEPTANCE_COMMANDS"))
		if len(acceptance) == 0 {
			return checks, nil
		}
		return &worker.CompositeCheckRunner{Runners: []worker.CheckRunner{
			checks,
			&worker.ExecCheckRunner{CheckAction: checkAction, Dir: dir, Commands: acceptance, Label: "acceptance"},
		}}, nil
	default:
		return nil, fmt.Errorf("worker: unknown RUNTIME_ADAPTER %q", cfg.RuntimeAdapter)
	}
}

// parseCheckCommands turns CHECK_COMMANDS into argv slices, one command per
// entry, split on whitespace. Commands are separated by ';' OR newlines: the
// dispatcher renders CHECK_COMMANDS into a single-line quoted YAML env value, so
// a multi-line value has its newlines FOLDED TO SPACES by the YAML parser before
// the worker ever sees it (which silently merged "go build ./..." and
// "go test ./..." into one bogus command). ';' survives that round-trip, so the
// harness-config uses it; newline splitting is kept for direct/back-compat use.
func parseCheckCommands(s string) [][]string {
	var cmds [][]string
	s = strings.ReplaceAll(s, ";", "\n")
	for _, line := range strings.Split(s, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			cmds = append(cmds, fields)
		}
	}
	return cmds
}

// runPrompt builds the agent's run prompt. On the real model paths (claude /
// codex) it renders prompts/run.md with the live issue title/body fetched from
// the Git provider, so the agent knows the actual task. The stub path — and any
// fetch failure or a provider that can't read issues — falls back to the PROMPT
// env the dispatcher set (run.md rendered with the context it had, sans title/body).
func runPrompt(ctx context.Context, cfg *config.Config, prov gitprovider.Provider, store *worker.PGStore, taskID uuid.UUID, owner, repo, branch, baseBranch string) string {
	envPrompt := os.Getenv("PROMPT")
	if cfg.RuntimeAdapter != config.RuntimeAdapterClaude && cfg.RuntimeAdapter != config.RuntimeAdapterCodex {
		return envPrompt
	}
	reader, ok := prov.(gitprovider.IssueReader)
	if !ok {
		return envPrompt
	}
	num, err := strconv.Atoi(os.Getenv("ISSUE_NUMBER"))
	if err != nil {
		return envPrompt
	}
	iss, err := reader.GetIssue(ctx, owner, repo, num)
	if err != nil {
		fmt.Fprintf(os.Stderr, "worker: fetch issue #%d for run prompt (falling back to env PROMPT): %v\n", num, err)
		return envPrompt
	}
	feedback := ""
	if raw, err := store.ReadReviewFeedback(ctx, taskID); err == nil {
		feedback = raw
	} else {
		fmt.Fprintf(os.Stderr, "worker: read review feedback (continuing without it): %v\n", err)
	}
	return prompts.RenderRun(prompts.RunData{
		IssueNumber:    iss.Number,
		RepoFullName:   owner + "/" + repo,
		Branch:         branch,
		BaseBranch:     baseBranch,
		IssueTitle:     iss.Title,
		IssueBody:      iss.Body,
		ReviewFeedback: feedback,
	})
}

// runArtifact is the small JSON run summary written to the BlobStore. The rich
// transcript-to-S3 artifact is Phase B (B0.1); this is enough for the smoke
// assertion that one run artifact exists.
func runArtifact(taskID uuid.UUID, branch string, cfg *config.Config) []byte {
	b, _ := json.Marshal(map[string]any{
		"task_id": taskID.String(),
		"branch":  branch,
		"adapter": string(cfg.RuntimeAdapter),
		"note":    "phase-a run artifact",
	})
	return b
}

func envUUID(key string) (uuid.UUID, error) {
	v := os.Getenv(key)
	if v == "" {
		return uuid.UUID{}, fmt.Errorf("%s is required", key)
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("%s=%q is not a UUID: %w", key, v, err)
	}
	return id, nil
}

func parseIntDefault(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not an int: %w", key, v, err)
	}
	return n, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// parseBoolDefault parses a bool env value, returning def on empty/invalid.
func parseBoolDefault(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

// dispatchEpoch is mandatory: a Job queued before stop may only start in the
// epoch it was authorized for, even if the fleet has already resumed.
func dispatchEpoch(raw string) (int64, error) {
	epoch, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || epoch < 0 {
		return 0, errors.New("FACTORY_STOP_EPOCH must be a nonnegative dispatcher-issued epoch")
	}
	return epoch, nil
}
