package config

import (
	"strings"
	"testing"
)

// baseline is a valid env-var map. Tests override single keys to exercise
// failure modes. An empty-string value means "treat this var as unset"
// (our loader uses os.Getenv which returns "" for both).
func baseline() map[string]string {
	return map[string]string{
		"RUNTIME_AUTH":           "apikey",
		"RUNTIME_ADAPTER":        "claude",
		"BLOBSTORE_BACKEND":      "s3",
		"SECRETSTORE_BACKEND":    "aws-sm",
		"GIT_PROVIDER":           "github",
		"APPROVAL_CHANNEL":       "slack",
		"LOG_SINK":               "cloudwatch",
		"METRICS_BACKEND":        "emf",
		"WORKER_MAX_CONCURRENCY": "1",
		"WORKER_RUN_AS_UID":      "1000",
		"AWS_REGION":             "us-west-2",
		"GIT_BASE_URL":           "https://github.com",
		"GIT_WEBHOOK_SECRET":     "gh-webhook",
		"GIT_TOKEN_SECRET_NAME":  "gh-token",
		"S3_ENDPOINT":            "",
		"S3_BUCKET":              "agent-harness-local",
		"S3_FORCE_PATH_STYLE":    "",
		"SLACK_API_BASE_URL":     "",
		"SLACK_SIGNING_SECRET":   "",
		"LOKI_URL":               "",
		"HOST_CLAUDE_DIR":        "",
	}
}

func runLoad(t *testing.T, overrides map[string]string) (*Config, error) {
	t.Helper()
	env := baseline()
	for k, v := range overrides {
		env[k] = v
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	return Load()
}

func TestLoad_HappyAPIKey(t *testing.T) {
	c, err := runLoad(t, nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if c.RuntimeAuth != RuntimeAuthAPIKey {
		t.Errorf("RuntimeAuth = %q, want %q", c.RuntimeAuth, RuntimeAuthAPIKey)
	}
	if c.WorkerMaxConcurrency != 1 {
		t.Errorf("WorkerMaxConcurrency = %d, want 1", c.WorkerMaxConcurrency)
	}
	if !c.S3ForcePathStyle {
		t.Errorf("S3ForcePathStyle default should be true")
	}
	if c.S3Bucket != "agent-harness-local" {
		t.Errorf("S3Bucket = %q, want agent-harness-local", c.S3Bucket)
	}
}

func TestLoad_S3BucketRequiredForS3(t *testing.T) {
	_, err := runLoad(t, map[string]string{"S3_BUCKET": ""})
	if err == nil || !strings.Contains(err.Error(), "S3_BUCKET") {
		t.Fatalf("expected S3_BUCKET error when BLOBSTORE_BACKEND=s3, got: %v", err)
	}
}

func TestLoad_HappyHostMount(t *testing.T) {
	c, err := runLoad(t, map[string]string{
		"RUNTIME_AUTH":    "host-mount",
		"HOST_CLAUDE_DIR": "/home/runner/.claude",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if c.RuntimeAuth != RuntimeAuthHostMount {
		t.Errorf("RuntimeAuth = %q, want %q", c.RuntimeAuth, RuntimeAuthHostMount)
	}
	if c.HostClaudeDir != "/home/runner/.claude" {
		t.Errorf("HostClaudeDir = %q", c.HostClaudeDir)
	}
}

// Enum validation — every seam-selector field gets the same shape of test:
// (a) missing → error mentioning the var, (b) wrong value → error mentioning the var.
func TestLoad_EnumValidation(t *testing.T) {
	cases := []struct {
		envKey  string
		bogus   string
		empty   string // sentinel for the missing-required case
		mention string // substring expected in the error
	}{
		{"RUNTIME_AUTH", "potato", "", "RUNTIME_AUTH"},
		{"RUNTIME_ADAPTER", "potato", "", "RUNTIME_ADAPTER"},
		{"BLOBSTORE_BACKEND", "potato", "", "BLOBSTORE_BACKEND"},
		{"SECRETSTORE_BACKEND", "potato", "", "SECRETSTORE_BACKEND"},
		{"GIT_PROVIDER", "potato", "", "GIT_PROVIDER"},
		{"APPROVAL_CHANNEL", "potato", "", "APPROVAL_CHANNEL"},
		{"LOG_SINK", "potato", "", "LOG_SINK"},
		{"METRICS_BACKEND", "potato", "", "METRICS_BACKEND"},
	}

	for _, tc := range cases {
		t.Run(tc.envKey+"_missing", func(t *testing.T) {
			_, err := runLoad(t, map[string]string{tc.envKey: tc.empty})
			if err == nil {
				t.Fatalf("expected error for missing %s", tc.envKey)
			}
			if !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("error %q should mention %s", err, tc.mention)
			}
		})
		t.Run(tc.envKey+"_bogus", func(t *testing.T) {
			_, err := runLoad(t, map[string]string{tc.envKey: tc.bogus})
			if err == nil {
				t.Fatalf("expected error for bogus %s=%s", tc.envKey, tc.bogus)
			}
			if !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("error %q should mention %s", err, tc.mention)
			}
		})
	}
}

func TestLoad_HostMountRequiresClaudeDir(t *testing.T) {
	_, err := runLoad(t, map[string]string{
		"RUNTIME_AUTH":    "host-mount",
		"HOST_CLAUDE_DIR": "",
	})
	if err == nil || !strings.Contains(err.Error(), "HOST_CLAUDE_DIR") {
		t.Fatalf("expected HOST_CLAUDE_DIR error, got: %v", err)
	}
}

func TestLoad_HostMountRequiresAbsolutePath(t *testing.T) {
	_, err := runLoad(t, map[string]string{
		"RUNTIME_AUTH":    "host-mount",
		"HOST_CLAUDE_DIR": "relative/path",
	})
	if err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("expected absolute-path error, got: %v", err)
	}
}

func TestLoad_LokiRequiresURL(t *testing.T) {
	_, err := runLoad(t, map[string]string{
		"LOG_SINK": "loki",
		"LOKI_URL": "",
	})
	if err == nil || !strings.Contains(err.Error(), "LOKI_URL") {
		t.Fatalf("expected LOKI_URL error, got: %v", err)
	}
}

func TestLoad_WorkerMaxConcurrencyMinimum(t *testing.T) {
	_, err := runLoad(t, map[string]string{"WORKER_MAX_CONCURRENCY": "0"})
	if err == nil || !strings.Contains(err.Error(), "WORKER_MAX_CONCURRENCY") {
		t.Fatalf("expected minimum error for 0, got: %v", err)
	}
}

// The [1,2] hard cap is subscription-driven and only binds in host-mount mode.
func TestLoad_WorkerMaxConcurrencyCapHostMountOnly(t *testing.T) {
	hostMount := map[string]string{
		"RUNTIME_AUTH":    "host-mount",
		"HOST_CLAUDE_DIR": "/home/runner/.claude",
	}
	for _, v := range []string{"3", "99"} {
		t.Run("host-mount_WMC="+v, func(t *testing.T) {
			env := map[string]string{"WORKER_MAX_CONCURRENCY": v}
			for k, hv := range hostMount {
				env[k] = hv
			}
			_, err := runLoad(t, env)
			if err == nil || !strings.Contains(err.Error(), "WORKER_MAX_CONCURRENCY") {
				t.Fatalf("expected cap error for %s under host-mount, got: %v", v, err)
			}
		})
	}
	t.Run("apikey_WMC=8_allowed", func(t *testing.T) {
		c, err := runLoad(t, map[string]string{"WORKER_MAX_CONCURRENCY": "8"})
		if err != nil {
			t.Fatalf("apikey mode should not cap concurrency at 2, got: %v", err)
		}
		if c.WorkerMaxConcurrency != 8 {
			t.Errorf("WorkerMaxConcurrency = %d, want 8", c.WorkerMaxConcurrency)
		}
	})
}

func TestLoad_WorkerMaxConcurrencyDefaultsToOne(t *testing.T) {
	c, err := runLoad(t, map[string]string{"WORKER_MAX_CONCURRENCY": ""})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if c.WorkerMaxConcurrency != 1 {
		t.Errorf("default WorkerMaxConcurrency = %d, want 1", c.WorkerMaxConcurrency)
	}
}

// WORKER_RUN_AS_UID is host-mount plumbing (init-container chown target);
// required there, optional in apikey mode.
func TestLoad_WorkerRunAsUIDRequiredForHostMount(t *testing.T) {
	_, err := runLoad(t, map[string]string{
		"RUNTIME_AUTH":      "host-mount",
		"HOST_CLAUDE_DIR":   "/home/runner/.claude",
		"WORKER_RUN_AS_UID": "",
	})
	if err == nil || !strings.Contains(err.Error(), "WORKER_RUN_AS_UID") {
		t.Fatalf("expected WORKER_RUN_AS_UID error, got: %v", err)
	}
}

func TestLoad_WorkerRunAsUIDOptionalForAPIKey(t *testing.T) {
	c, err := runLoad(t, map[string]string{"WORKER_RUN_AS_UID": ""})
	if err != nil {
		t.Fatalf("apikey mode should not require WORKER_RUN_AS_UID, got: %v", err)
	}
	if c.WorkerRunAsUID != 0 {
		t.Errorf("WorkerRunAsUID = %d, want 0 (image default)", c.WorkerRunAsUID)
	}
}

func TestLoad_WorkerRunAsUIDNotInt(t *testing.T) {
	_, err := runLoad(t, map[string]string{"WORKER_RUN_AS_UID": "ubuntu"})
	if err == nil || !strings.Contains(err.Error(), "WORKER_RUN_AS_UID") {
		t.Fatalf("expected parse error, got: %v", err)
	}
}

func TestLoad_AWSRegionRequired(t *testing.T) {
	_, err := runLoad(t, map[string]string{"AWS_REGION": ""})
	if err == nil || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Fatalf("expected AWS_REGION error, got: %v", err)
	}
}

func TestLoad_GitBaseURLRequired(t *testing.T) {
	_, err := runLoad(t, map[string]string{"GIT_BASE_URL": ""})
	if err == nil || !strings.Contains(err.Error(), "GIT_BASE_URL") {
		t.Fatalf("expected GIT_BASE_URL error, got: %v", err)
	}
}

// An empty GIT_CLONE_BASE_URL falls back to GIT_BASE_URL (Gitea/same-host case).
func TestLoad_GitCloneBaseURLDefaultsToBase(t *testing.T) {
	c, err := runLoad(t, map[string]string{"GIT_BASE_URL": "http://gitea:3000", "GIT_CLONE_BASE_URL": ""})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.GitCloneBaseURL != "http://gitea:3000" {
		t.Errorf("GitCloneBaseURL = %q, want it to default to GIT_BASE_URL", c.GitCloneBaseURL)
	}
}

// An explicit GIT_CLONE_BASE_URL is honored independently of GIT_BASE_URL — the
// GitHub case (API api.github.com, git github.com).
func TestLoad_GitCloneBaseURLHonoredWhenSet(t *testing.T) {
	c, err := runLoad(t, map[string]string{"GIT_BASE_URL": "https://api.github.com", "GIT_CLONE_BASE_URL": "https://github.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.GitBaseURL != "https://api.github.com" || c.GitCloneBaseURL != "https://github.com" {
		t.Errorf("GitBaseURL=%q GitCloneBaseURL=%q, want api.github.com / github.com", c.GitBaseURL, c.GitCloneBaseURL)
	}
}

func TestLoad_CollectsMultipleErrors(t *testing.T) {
	_, err := runLoad(t, map[string]string{
		"RUNTIME_AUTH":    "",
		"RUNTIME_ADAPTER": "",
		"GIT_BASE_URL":    "",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{"RUNTIME_AUTH", "RUNTIME_ADAPTER", "GIT_BASE_URL"} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected error to mention %s; got: %q", want, msg)
		}
	}
}

func TestLoad_S3ForcePathStyleHonored(t *testing.T) {
	cases := []struct {
		v    string
		want bool
	}{
		{"true", true},
		{"false", false},
		{"1", true},
		{"0", false},
		{"", true}, // default
	}
	for _, tc := range cases {
		t.Run("v="+tc.v, func(t *testing.T) {
			c, err := runLoad(t, map[string]string{"S3_FORCE_PATH_STYLE": tc.v})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.S3ForcePathStyle != tc.want {
				t.Errorf("S3ForcePathStyle = %v, want %v", c.S3ForcePathStyle, tc.want)
			}
		})
	}
}
