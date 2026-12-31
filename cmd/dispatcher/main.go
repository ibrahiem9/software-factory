// Command dispatcher polls the jobs queue (SELECT ... FOR UPDATE SKIP LOCKED)
// and creates one Kubernetes Job per leased job from the worker template, plus
// the single infra-error re-create that is its only retry (rev 21 —
// master-plan §"Queue and workflow engine"). One active instance at a time,
// elected via a Postgres advisory lock. It does NOT shell `claude`.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	_ "github.com/lib/pq"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	"github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	"github.com/ibrahiem9/software-factory-public/internal/metrics"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
)

const defaultTemplatePath = "/etc/worker/job.yaml"

// passthroughVars are the deployment-wide ${...} placeholders in the worker Job
// template (local/manifests/worker/job.yaml) that the dispatcher forwards from
// its own environment. Per-job placeholders (JOB_ID, REPO_OWNER, …) are set by
// the Renderer; these are the shared seam/config values. Keep in sync with the
// template — a missing key fails the render loudly rather than applying a
// half-rendered manifest.
var passthroughVars = []string{
	"ALLOWED_TOOLS", "CHECK_COMMANDS", "GIT_USER", "GIT_TOKEN_SECRET_NAME",
	"RUNTIME_AUTH", "RUNTIME_ADAPTER", "WORKER_MAX_CONCURRENCY", "WORKER_RUN_AS_UID",
	"BLOBSTORE_BACKEND", "SECRETSTORE_BACKEND", "GIT_PROVIDER", "GIT_BASE_URL",
	"GIT_CLONE_BASE_URL",
	"GIT_WEBHOOK_SECRET", "APPROVAL_CHANNEL", "LOG_SINK", "LOKI_URL", "METRICS_BACKEND",
	"AWS_REGION", "S3_BUCKET", "S3_ENDPOINT", "STUB_OUTCOME", "STUB_CHECK_FAIL_ROUNDS",
	"BASE_BRANCH", "REVIEW_GIT_TOKEN_SECRET_NAME",
	"REVIEW_APP_ID", "REVIEW_APP_INSTALLATION_ID",
}

// passthroughDefaults give YAML-valid values when an env var is unset, so the
// template still decodes (e.g. an empty runAsUser would be acceptable but 0 is
// clearer).
var passthroughDefaults = map[string]string{
	"WORKER_RUN_AS_UID":      "0",
	"WORKER_MAX_CONCURRENCY": "1",
	"STUB_CHECK_FAIL_ROUNDS": "0",
	// BASE_BRANCH is in passthroughVars, so buildBaseVars always seeds the key —
	// which would shadow the Renderer's own "main" fallback with "". Default it
	// here so a rendered worker Job never gets an empty base branch.
	"BASE_BRANCH":                  "main",
	"REVIEW_GIT_TOKEN_SECRET_NAME": "reviewer-git-token",
	"REVIEW_APP_ID":                "",
	"REVIEW_APP_INSTALLATION_ID":   "",
	// Empty is YAML-valid so the render never fails on an unset LOKI_URL; the
	// worker's config.Load still enforces it non-empty when LOG_SINK=loki.
	"LOKI_URL": "",
	// Empty is YAML-valid; the worker's config.Load defaults an empty
	// GIT_CLONE_BASE_URL to GIT_BASE_URL (Gitea/same-host). GitHub sets it to
	// https://github.com in harness-config so git ≠ the api.github.com API host.
	"GIT_CLONE_BASE_URL": "",
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "dispatcher: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	workerImage := os.Getenv("WORKER_IMAGE")
	if workerImage == "" {
		return errors.New("WORKER_IMAGE is required")
	}

	tmpl, err := os.ReadFile(orDefault(os.Getenv("WORKER_JOB_TEMPLATE_PATH"), defaultTemplatePath))
	if err != nil {
		return fmt.Errorf("read worker Job template: %w", err)
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return fmt.Errorf("open postgres: %w", err)
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}

	creator, err := dispatcher.NewInClusterCreator()
	if err != nil {
		return err
	}

	// Prometheus instrumentation seam (A18). The dispatcher has no HTTP server of
	// its own, so when METRICS_BACKEND=prometheus we run a minimal /metrics +
	// /healthz server alongside the dispatch loop; the kube-prometheus-stack
	// `full` profile scrapes it via the dispatcher ServiceMonitor.
	var dispMetrics *metrics.Dispatcher
	if cfg.MetricsBackend == config.MetricsPrometheus {
		dispMetrics = metrics.NewDispatcher()
		go metrics.Serve(ctx, orDefault(os.Getenv("METRICS_LISTEN_ADDR"), metrics.DefaultListenAddr), log)
	}

	d := &dispatcher.Dispatcher{
		Store:     dispatcher.NewPGStore(db),
		Safety:    &safety.PGStore{DB: db},
		Broker:    &safety.PGStore{DB: db},
		BrokerURL: orDefault(os.Getenv("FACTORY_BROKER_URL"), "http://orchestrator.agent-platform.svc.cluster.local:8080"),
		Creator:   creator,
		Renderer: &dispatcher.Renderer{
			Template:            tmpl,
			WorkerImage:         workerImage,
			Base:                buildBaseVars(),
			RuntimeAuth:         cfg.RuntimeAuth,
			AnthropicSecretName: orDefault(os.Getenv("ANTHROPIC_SECRET_NAME"), "anthropic-api-key"),
			// Global PR-open approval-gate default (B5). Empty/invalid → false
			// (PR opens inline); a project's require_pr_approval overrides it.
			GlobalRequirePRApproval: parseBoolDefault("AGENT_REQUIRE_PR_APPROVAL", false),
		},
		Owner:       ownerID(),
		RuntimeType: cfg.RuntimeAdapter.JobRuntimeType(),
		Log:         log,
		Metrics:     dispMetrics,
	}

	log.Info("dispatcher starting", "owner", d.Owner, "worker_image", workerImage)
	if err := d.Run(ctx, db, 0); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// buildBaseVars collects the deployment-wide template vars from the dispatcher's
// environment, applying defaults for the few that must be YAML-valid.
func buildBaseVars() map[string]string {
	base := make(map[string]string, len(passthroughVars))
	for _, k := range passthroughVars {
		v := os.Getenv(k)
		if v == "" {
			v = passthroughDefaults[k] // "" if no default
		}
		base[k] = v
	}
	return base
}

// ownerID identifies this dispatcher replica for the job lease (the pod name via
// the downward API, falling back to the hostname).
func ownerID() string {
	if p := os.Getenv("POD_NAME"); p != "" {
		return p
	}
	if h, err := os.Hostname(); err == nil {
		return h
	}
	return "dispatcher"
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
