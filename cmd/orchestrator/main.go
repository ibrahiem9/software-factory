// Command orchestrator runs the long-lived control plane: the Git-provider
// webhook receiver, the manual POST /tasks override, and the task-lifecycle
// reconcile loop that maps each job's terminal outcome onto its task (rev 21 —
// master-plan §"Queue and workflow engine"). It does NOT shell `claude` and is
// NOT a phase router; the self-correction loop lives in the worker.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/lib/pq"

	"github.com/ibrahiem9/software-factory/internal/approvalchannel"
	"github.com/ibrahiem9/software-factory/internal/blobstore"
	"github.com/ibrahiem9/software-factory/internal/config"
	"github.com/ibrahiem9/software-factory/internal/gitprovider"
	"github.com/ibrahiem9/software-factory/internal/intake"
	"github.com/ibrahiem9/software-factory/internal/metrics"
	"github.com/ibrahiem9/software-factory/internal/orchestrator"
	"github.com/ibrahiem9/software-factory/internal/planning"
	"github.com/ibrahiem9/software-factory/internal/safety"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	defaultListenAddr        = ":8080"
	defaultReconcileInterval = 5 * time.Second
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "orchestrator: %v\n", err)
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

	policy := &safety.PGStore{DB: db}
	// Stop reconciliation is independent of intake enablement and agent runtime.
	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("fleet safety Kubernetes config: %w", err)
	}
	kubeConfig.Timeout = 5 * time.Second
	kubeClient, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		return err
	}
	fleet := &safety.Controller{Store: policy, Jobs: safety.KubernetesJobs{Client: kubeClient, Evidence: policy}, Log: log}
	// Validate auth configuration without emitting secrets. Empty admin tokens
	// leave only emergency Kubernetes operator recovery available.
	stopToken, resumeToken := os.Getenv("FACTORY_STOP_TOKEN"), os.Getenv("FACTORY_RESUME_TOKEN")
	if stopToken != "" && os.Getenv("FACTORY_OPERATOR_ID") == "" {
		return errors.New("FACTORY_OPERATOR_ID required for fleet stop")
	}
	if resumeToken != "" && (resumeToken == stopToken || os.Getenv("FACTORY_RECOVERY_OPERATOR_ID") == "") {
		return errors.New("fleet resume requires a distinct token and FACTORY_RECOVERY_OPERATOR_ID")
	}
	go func() {
		if err := fleet.Run(ctx, time.Second); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("fleet safety controller stopped", "err", err)
		}
	}()
	store := orchestrator.NewPGStore(db)
	ingestor := &orchestrator.Ingestor{Store: store, Safety: policy, Log: log, RuntimeType: cfg.RuntimeAdapter.JobRuntimeType()}

	// ApprovalChannel seam: post lifecycle notifications + approval requests to
	// Slack (EKS) or fake-Slack (local), both speaking chat.postMessage. A blank
	// base URL selects the no-op channel.
	slackSigningSecret := os.Getenv("SLACK_SIGNING_SECRET_VALUE") // value (vs name in cfg.SlackSigningSecret)
	notifier := approvalchannel.New(cfg.SlackAPIBaseURL, os.Getenv("SLACK_BOT_TOKEN"), orDefault(os.Getenv("SLACK_CHANNEL"), "agent-harness"))

	// Prometheus instrumentation seam (A18). METRICS_BACKEND=prometheus (local
	// default) registers the metric set and exposes it on /metrics; any other
	// backend leaves it nil and the nil-safe call sites no-op.
	var orchMetrics *metrics.Orchestrator
	if cfg.MetricsBackend == config.MetricsPrometheus {
		orchMetrics = metrics.NewOrchestrator()
	}

	// PR-open approval gate (B5): the Interactor opens the held PR on approval,
	// using the same gitprovider client the poller uses. Built best-effort — nil
	// when no GIT_TOKEN is set (an Approve then returns a clear "not configured"
	// error; recovery approvals are unaffected).
	prProvider := buildPRProvider(cfg, os.Getenv("GIT_TOKEN"), log)

	srv := &orchestrator.Server{
		Ingestor:      ingestor,
		SafetyAdmin:   safety.Handler{Controller: fleet, StopToken: stopToken, ResumeToken: resumeToken, Actor: os.Getenv("FACTORY_OPERATOR_ID"), RecoveryActor: os.Getenv("FACTORY_RECOVERY_OPERATOR_ID")},
		WebhookSecret: os.Getenv("GIT_WEBHOOK_SECRET_VALUE"), // the HMAC secret value (vs the *name* in config)
		Interactor:    &orchestrator.Interactor{Store: store, Safety: policy, Log: log, SigningSecret: slackSigningSecret, Provider: prProvider},
		Log:           log,
		Metrics:       orchMetrics,
	}
	if err := configureReviewArchive(srv, db); err != nil {
		return err
	}
	if token := os.Getenv("FACTORY_INTAKE_TOKEN"); token != "" {
		if os.Getenv("FACTORY_OPERATOR_ID") == "" {
			return errors.New("FACTORY_OPERATOR_ID is required with FACTORY_INTAKE_TOKEN")
		}
		if cfg.GitProvider != config.GitProviderGitHub || os.Getenv("GIT_TOKEN") == "" {
			return errors.New("factory intake requires GitHub and GIT_TOKEN")
		}
		blobs, err := blobstore.NewFromConfig(ctx, cfg)
		if err != nil {
			return err
		}
		allow := func(raw string) map[string]bool {
			result := map[string]bool{}
			for _, v := range strings.Split(raw, ",") {
				if v = strings.TrimSpace(v); v != "" {
					result[v] = true
				}
			}
			return result
		}
		factory := &intake.Service{Safety: policy, Store: &intake.PGStore{DB: db}, Blobs: blobs, Repos: gitprovider.NewGitHub(cfg.GitBaseURL, os.Getenv("GIT_TOKEN"), nil), Namespaces: intake.KubernetesNamespaces{Client: kubeClient}, Policy: intake.Policy{MaxConcurrentJobs: 4, AllowedImages: allow(os.Getenv("FACTORY_ALLOWED_IMAGES")), AllowedProfiles: allow("github-code,browser-internal"), AllowedPreviewTargets: allow("internal-k3d"), AllowedReviewers: allow(os.Getenv("FACTORY_ALLOWED_REVIEWERS"))}, Actor: os.Getenv("FACTORY_OPERATOR_ID")}
		srv.FactoryIntake = intake.Handler{Service: factory, Token: token}
		srv.FactoryPlanning = planning.Handler{Service: &planning.Service{DB: db, Safety: policy, Issues: gitprovider.NewGitHub(cfg.GitBaseURL, os.Getenv("GIT_TOKEN"), nil), Actor: os.Getenv("FACTORY_OPERATOR_ID")}, Token: token}
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				if err := factory.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
					log.Error("factory intake reconciliation failed", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	// External review feedback: a supervisor that reviews pull requests outside
	// the in-orchestrator review gate can post rejection findings here so the
	// worker gets a bounded correction round instead of the change parking for a
	// human. Requires its own token and the operator identity for the audit row.
	if token := os.Getenv("FACTORY_REVIEW_FEEDBACK_TOKEN"); token != "" {
		if os.Getenv("FACTORY_OPERATOR_ID") == "" {
			return errors.New("FACTORY_OPERATOR_ID is required with FACTORY_REVIEW_FEEDBACK_TOKEN")
		}
		srv.ExternalReview = orchestrator.ExternalReviewHandler{
			Store: store,
			Token: token,
			Actor: os.Getenv("FACTORY_OPERATOR_ID"),
			Log:   log,
		}
	}
	// Per-task cost cap (B5): the global default applied when a project sets no
	// task_budget_usd override. Empty/0/unparseable → disabled (only per-project
	// overrides cap). Enforced in the reconcile loop.
	taskBudget := parseFloatDefault(os.Getenv("AGENT_TASK_BUDGET_USD"), 0)
	// Verification gate (H2): after a verification passes the reconciler opens the
	// held PR with the same provider the Interactor uses (prProvider), resolving the
	// per-project require_pr_approval against this global default to choose
	// open-the-PR vs chain-to-approval.
	globalRequirePRApproval := parseBoolDefault("AGENT_REQUIRE_PR_APPROVAL", false)
	reconciler := &orchestrator.Reconciler{
		Store: store, Safety: policy, Log: log, Notify: notifier, Metrics: orchMetrics,
		GlobalTaskBudgetUSD:     taskBudget,
		Provider:                prProvider,
		GlobalRequirePRApproval: globalRequirePRApproval,
	}
	if taskBudget > 0 {
		log.Info("per-task cost cap enabled", "global_cap_usd", taskBudget)
	}

	// Polling-ingestion seam (B8b): when GIT_POLL_INTERVAL is set (>0), the
	// orchestrator polls each project's labeled issues instead of (or alongside)
	// the webhook receiver — the local-mode path for a real GitHub repo with no
	// public ingress on the box. Disabled by default; the webhook path is
	// unaffected.
	poller, pollInterval, err := buildPoller(cfg, ingestor, store, log, orchMetrics)
	if err != nil {
		return err
	}

	listenAddr := orDefault(os.Getenv("ORCHESTRATOR_LISTEN_ADDR"), defaultListenAddr)
	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Reconcile loop.
	go func() {
		if err := reconciler.Run(ctx, defaultReconcileInterval); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("reconcile loop stopped", "err", err)
		}
	}()

	// Poll loop (only when enabled).
	if poller != nil {
		log.Info("polling ingestion enabled", "interval", pollInterval.String())
		go func() {
			if err := poller.Run(ctx, pollInterval); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("poll loop stopped", "err", err)
			}
		}()
	}

	// HTTP server with graceful shutdown on signal.
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Info("orchestrator listening", "addr", listenAddr)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	return nil
}

// buildPoller constructs the polling-ingestion loop when GIT_POLL_INTERVAL is
// set to a positive duration. It returns (nil, 0, nil) when polling is disabled
// (the default — Gitea/EKS use webhooks). The IssueLister is built from the same
// GIT_PROVIDER/GIT_BASE_URL config the worker uses, with the PAT/token from
// GIT_TOKEN (the git-bot-token secret value, injected into the orchestrator pod
// in the polling deployment).
func buildPoller(cfg *config.Config, ingestor *orchestrator.Ingestor, store orchestrator.Store, log *slog.Logger, m *metrics.Orchestrator) (*orchestrator.Poller, time.Duration, error) {
	raw := os.Getenv("GIT_POLL_INTERVAL")
	if raw == "" {
		return nil, 0, nil
	}
	interval, err := time.ParseDuration(raw)
	if err != nil {
		return nil, 0, fmt.Errorf("GIT_POLL_INTERVAL=%q is not a duration: %w", raw, err)
	}
	if interval <= 0 {
		return nil, 0, nil
	}

	lister, err := buildIssueLister(cfg, os.Getenv("GIT_TOKEN"))
	if err != nil {
		return nil, 0, err
	}
	return &orchestrator.Poller{
		Store:    store,
		Lister:   lister,
		Ingestor: ingestor,
		Log:      log,
		Metrics:  m,
	}, interval, nil
}

// buildPRProvider builds the gitprovider.Provider the Interactor uses to open a
// held PR on approval (B5), mirroring buildIssueLister. Returns nil (logged)
// when no token is set or the provider is unsupported — Approve then fails with
// a clear "not configured" message rather than panicking, and the default
// no-gate deployments (which never produce a PR-gate approval) are unaffected.
func buildPRProvider(cfg *config.Config, token string, log *slog.Logger) gitprovider.Provider {
	if token == "" {
		log.Info("PR-approval provider not configured (no GIT_TOKEN); Approve will be unavailable")
		return nil
	}
	switch cfg.GitProvider {
	case config.GitProviderGitHub:
		return gitprovider.NewGitHub(cfg.GitBaseURL, token, nil)
	case config.GitProviderGitea:
		return gitprovider.NewGitea(cfg.GitBaseURL, token, nil)
	default:
		log.Warn("PR-approval provider unsupported", "git_provider", cfg.GitProvider)
		return nil
	}
}

// buildIssueLister selects the gitprovider IssueLister from config, mirroring
// the worker's buildGitProvider. Both GitHub and Gitea clients implement
// IssueLister; the token is required (the API read needs auth on a private repo).
func buildIssueLister(cfg *config.Config, token string) (gitprovider.IssueLister, error) {
	if token == "" {
		return nil, fmt.Errorf("GIT_TOKEN is required when GIT_POLL_INTERVAL is set (issue list auth)")
	}
	switch cfg.GitProvider {
	case config.GitProviderGitHub:
		return gitprovider.NewGitHub(cfg.GitBaseURL, token, nil), nil
	case config.GitProviderGitea:
		return gitprovider.NewGitea(cfg.GitBaseURL, token, nil), nil
	default:
		return nil, fmt.Errorf("orchestrator: GIT_PROVIDER %q not supported for polling", cfg.GitProvider)
	}
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// parseFloatDefault parses a float env value, returning def on empty/invalid.
func parseFloatDefault(v string, def float64) float64 {
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

// parseBoolDefault reads a bool env var by key, returning def on empty/invalid.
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
