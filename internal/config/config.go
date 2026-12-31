// Package config is the single source of truth for substitution-seam
// selection. Load() reads env vars and returns a typed Config consumed by
// the orchestrator, dispatcher, and worker pods. Seam selection belongs in
// configuration, not in distributed `if local` checks throughout the code.
//
// See local-setup-plan.md §"Substitution-seam mapping" for the
// authoritative env-var contract.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// --- Seam-selector enums -----------------------------------------------------

type RuntimeAuth string

const (
	// RuntimeAuthAPIKey is the default in every mode (EKS and local):
	// ANTHROPIC_API_KEY reaches the worker via the SecretStore seam.
	RuntimeAuthAPIKey RuntimeAuth = "apikey"
	// RuntimeAuthHostMount is the local-mode fallback for operators without
	// an API key: the host's ~/.claude/ CLI session is bridged into the
	// worker pod. Single-operator only; caps concurrency at 2.
	RuntimeAuthHostMount RuntimeAuth = "host-mount"
)

type RuntimeAdapter string

const (
	RuntimeAdapterClaude RuntimeAdapter = "claude"
	RuntimeAdapterCodex  RuntimeAdapter = "codex"
	RuntimeAdapterStub   RuntimeAdapter = "stub"
)

// JobRuntimeType maps the runtime adapter to the jobs.runtime_type enum value
// (the schema uses 'claude_code', not 'claude'). Used by the orchestrator and
// dispatcher when they insert a job row so the recorded runtime matches what the
// worker will actually run, rather than a hardcoded placeholder.
func (a RuntimeAdapter) JobRuntimeType() string {
	switch a {
	case RuntimeAdapterClaude:
		return "claude_code"
	case RuntimeAdapterCodex:
		return "codex"
	default:
		return "stub"
	}
}

type BlobstoreBackend string

const (
	BlobstoreS3 BlobstoreBackend = "s3"
)

type SecretstoreBackend string

const (
	SecretstoreAWSSM  SecretstoreBackend = "aws-sm"
	SecretstoreK8sEnv SecretstoreBackend = "k8s-env"
)

type GitProvider string

const (
	GitProviderGitHub GitProvider = "github"
	GitProviderGitea  GitProvider = "gitea"
)

type ApprovalChannel string

const (
	ApprovalSlack     ApprovalChannel = "slack"
	ApprovalFakeSlack ApprovalChannel = "fake-slack"
)

type LogSink string

const (
	LogSinkCloudWatch LogSink = "cloudwatch"
	LogSinkLoki       LogSink = "loki"
)

type MetricsBackend string

const (
	MetricsEMF        MetricsBackend = "emf"
	MetricsPrometheus MetricsBackend = "prometheus"
)

// --- Config ------------------------------------------------------------------

// Config holds every substitution-seam selection plus the policy knobs
// shared by all harness binaries. It is intentionally a flat struct so
// table-driven tests can build expected values inline.
type Config struct {
	RuntimeAuth          RuntimeAuth
	RuntimeAdapter       RuntimeAdapter
	WorkerMaxConcurrency int
	WorkerRunAsUID       int

	BlobstoreBackend BlobstoreBackend
	S3Endpoint       string
	S3Bucket         string
	S3ForcePathStyle bool
	AWSRegion        string

	SecretstoreBackend SecretstoreBackend

	GitProvider          GitProvider
	GitBaseURL           string
	GitCloneBaseURL      string
	GitWebhookSecretName string
	GitTokenSecretName   string

	ApprovalChannel    ApprovalChannel
	SlackAPIBaseURL    string // honored when ApprovalChannel = slack OR fake-slack
	SlackSigningSecret string // k8s secret name

	LogSink LogSink
	LokiURL string // required when LogSink = loki

	MetricsBackend MetricsBackend

	HostClaudeDir string // required when RuntimeAuth = host-mount (fallback mode)
}

// Load reads env vars and returns the resolved Config, or a joined error
// listing every problem found in one pass so the operator can fix them
// all at once.
func Load() (*Config, error) {
	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}

	c := &Config{}

	// Seam selectors — all required.
	ra, err := parseEnum("RUNTIME_AUTH", []RuntimeAuth{RuntimeAuthAPIKey, RuntimeAuthHostMount})
	c.RuntimeAuth = ra
	collect(err)

	rad, err := parseEnum("RUNTIME_ADAPTER", []RuntimeAdapter{RuntimeAdapterClaude, RuntimeAdapterCodex, RuntimeAdapterStub})
	c.RuntimeAdapter = rad
	collect(err)

	bb, err := parseEnum("BLOBSTORE_BACKEND", []BlobstoreBackend{BlobstoreS3})
	c.BlobstoreBackend = bb
	collect(err)

	sb, err := parseEnum("SECRETSTORE_BACKEND", []SecretstoreBackend{SecretstoreAWSSM, SecretstoreK8sEnv})
	c.SecretstoreBackend = sb
	collect(err)

	gp, err := parseEnum("GIT_PROVIDER", []GitProvider{GitProviderGitHub, GitProviderGitea})
	c.GitProvider = gp
	collect(err)

	ac, err := parseEnum("APPROVAL_CHANNEL", []ApprovalChannel{ApprovalSlack, ApprovalFakeSlack})
	c.ApprovalChannel = ac
	collect(err)

	ls, err := parseEnum("LOG_SINK", []LogSink{LogSinkCloudWatch, LogSinkLoki})
	c.LogSink = ls
	collect(err)

	mb, err := parseEnum("METRICS_BACKEND", []MetricsBackend{MetricsEMF, MetricsPrometheus})
	c.MetricsBackend = mb
	collect(err)

	// Worker policy.
	c.WorkerMaxConcurrency, err = parseIntDefault("WORKER_MAX_CONCURRENCY", 1)
	collect(err)
	if c.WorkerMaxConcurrency < 1 {
		collect(fmt.Errorf("WORKER_MAX_CONCURRENCY=%d must be >= 1", c.WorkerMaxConcurrency))
	}
	// The [1,2] hard cap is a subscription-rate-limit guard and only applies
	// when running on the operator's CLI session. API-key mode is bounded by
	// the account's TPM tier, not one human's bucket.
	if c.RuntimeAuth == RuntimeAuthHostMount && c.WorkerMaxConcurrency > 2 {
		collect(fmt.Errorf("WORKER_MAX_CONCURRENCY=%d out of range [1,2] when RUNTIME_AUTH=*** (subscription rate-limit cap)", c.WorkerMaxConcurrency))
	}

	// WORKER_RUN_AS_UID exists for host-mount wiring (the init container
	// chowns the copied ~/.claude/ to this UID). In apikey mode the worker
	// runs as the image's default user and the var is optional.
	if c.RuntimeAuth == RuntimeAuthHostMount {
		c.WorkerRunAsUID, err = parseIntRequired("WORKER_RUN_AS_UID")
	} else {
		c.WorkerRunAsUID, err = parseIntDefault("WORKER_RUN_AS_UID", 0)
	}
	collect(err)
	if c.WorkerRunAsUID < 0 {
		collect(fmt.Errorf("WORKER_RUN_AS_UID=%d must be non-negative", c.WorkerRunAsUID))
	}

	// Backend-specific sub-vars.
	c.S3Endpoint = os.Getenv("S3_ENDPOINT")
	c.S3Bucket = os.Getenv("S3_BUCKET")
	c.S3ForcePathStyle = parseBoolDefault("S3_FORCE_PATH_STYLE", true)
	c.AWSRegion = os.Getenv("AWS_REGION")
	if c.AWSRegion == "" {
		collect(errors.New("AWS_REGION is required"))
	}
	if c.BlobstoreBackend == BlobstoreS3 {
		// A single bucket holds every artifact, keyed by prod-shaped prefixes
		// (see internal/blobstore). Required in both EKS and local modes.
		if c.S3Bucket == "" {
			collect(errors.New("S3_BUCKET is required when BLOBSTORE_BACKEND=s3"))
		}
		// Empty S3Endpoint means "use AWS S3 default endpoint", which is fine
		// for the EKS path. Local-against-MinIO must set this explicitly, but
		// we don't hard-require it here — an empty endpoint is valid for prod.
	}

	c.GitBaseURL = os.Getenv("GIT_BASE_URL")
	// GitCloneBaseURL is the host the worker clones/pushes over HTTPS. It is
	// distinct from GitBaseURL because GitHub serves the REST API from
	// api.github.com but git from github.com; Gitea serves both from one host, so
	// an empty value falls back to GitBaseURL (the Gitea/GHES-with-same-host case).
	c.GitCloneBaseURL = os.Getenv("GIT_CLONE_BASE_URL")
	if c.GitCloneBaseURL == "" {
		c.GitCloneBaseURL = c.GitBaseURL
	}
	c.GitWebhookSecretName = os.Getenv("GIT_WEBHOOK_SECRET")
	c.GitTokenSecretName = os.Getenv("GIT_TOKEN_SECRET_NAME")
	if c.GitBaseURL == "" {
		collect(errors.New("GIT_BASE_URL is required"))
	}
	if c.GitWebhookSecretName == "" {
		collect(errors.New("GIT_WEBHOOK_SECRET is required"))
	}
	if c.GitTokenSecretName == "" {
		collect(errors.New("GIT_TOKEN_SECRET_NAME is required"))
	}

	c.SlackAPIBaseURL = os.Getenv("SLACK_API_BASE_URL")
	c.SlackSigningSecret = os.Getenv("SLACK_SIGNING_SECRET")

	c.LokiURL = os.Getenv("LOKI_URL")
	if c.LogSink == LogSinkLoki && c.LokiURL == "" {
		collect(errors.New("LOKI_URL is required when LOG_SINK=loki"))
	}

	c.HostClaudeDir = os.Getenv("HOST_CLAUDE_DIR")
	if c.RuntimeAuth == RuntimeAuthHostMount {
		if c.HostClaudeDir == "" {
			collect(errors.New("HOST_CLAUDE_DIR is required when RUNTIME_AUTH=host-mount"))
		} else if !filepath.IsAbs(c.HostClaudeDir) {
			collect(fmt.Errorf("HOST_CLAUDE_DIR=%q must be an absolute path", c.HostClaudeDir))
		}
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("config: %w", errors.Join(errs...))
	}
	return c, nil
}

// --- helpers -----------------------------------------------------------------

func parseEnum[T ~string](name string, allowed []T) (T, error) {
	var zero T
	v := os.Getenv(name)
	if v == "" {
		return zero, fmt.Errorf("%s is required (allowed: %v)", name, allowed)
	}
	for _, a := range allowed {
		if string(a) == v {
			return T(v), nil
		}
	}
	return zero, fmt.Errorf("%s=%q not in allowed values %v", name, v, allowed)
}

func parseIntRequired(name string) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return 0, fmt.Errorf("%s is required", name)
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not an int: %w", name, v, err)
	}
	return n, nil
}

func parseIntDefault(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("%s=%q is not an int: %w", name, v, err)
	}
	return n, nil
}

func parseBoolDefault(name string, def bool) bool {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}
