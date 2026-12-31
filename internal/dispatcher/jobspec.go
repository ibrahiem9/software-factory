package dispatcher

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	"github.com/ibrahiem9/software-factory-public/prompts"
)

// placeholderRe matches the ${VAR} substitution tokens in the worker Job
// template (local/manifests/worker/job.yaml).
var placeholderRe = regexp.MustCompile(`\$\{([A-Z0-9_]+)\}`)

// Template element names the dispatcher strips in apikey auth mode (the
// template is written for the host-mount fallback; master-plan rev 20 + the
// job.yaml header comment).
const (
	hostClaudeVolume = "host-claude"
	credsVolume      = "creds"
	copyCredsInit    = "copy-creds"
)

// Renderer turns the worker Job template plus a JobContext into a typed
// batchv1.Job. The template (the committed local/manifests/worker/job.yaml) is
// the stable env contract; the dispatcher supplies a value for every ${VAR} and
// fails closed if any is missing, so a half-rendered manifest is never applied.
type Renderer struct {
	Template    []byte             // worker Job YAML with ${...} placeholders
	WorkerImage string             // ${WORKER_IMAGE}
	Base        map[string]string  // deployment-wide pass-through seam vars
	RuntimeAuth config.RuntimeAuth // apikey strips the host-mount bits
	// AnthropicSecretName names the k8s secret holding ANTHROPIC_API_KEY,
	// injected into the worker in apikey mode.
	AnthropicSecretName string
	// GlobalRequirePRApproval is the deployment-wide PR-open approval-gate
	// default (AGENT_REQUIRE_PR_APPROVAL, B5), applied when a project sets no
	// require_pr_approval override. The Renderer resolves the effective value
	// into the worker's REQUIRE_PR_APPROVAL env.
	GlobalRequirePRApproval bool
}

// Render produces the worker Job for one leased job. It overlays the per-job
// vars onto the base seam vars, substitutes the template, decodes to a typed
// Job, applies the auth-mode adjustments, and pins the project namespace.
func (r *Renderer) Render(jc JobContext) (*batchv1.Job, error) {
	if jc.FactorySmoke {
		if jc.SmokeGrant == nil {
			return nil, fmt.Errorf("dispatcher: factory smoke requires scoped broker grant")
		}
		return r.renderIsolatedSmoke(jc)
	}

	vars := map[string]string{}
	for k, v := range r.Base {
		vars[k] = v
	}
	owner, name, _ := strings.Cut(jc.RepoFullName, "/")
	// Per-project toolchain overrides (B8c): a project may pin its own worker
	// image and check commands (Python repo → worker-full-py + pytest). Empty
	// falls back to the dispatcher's global default.
	workerImage := r.WorkerImage
	if jc.WorkerImage != "" {
		workerImage = jc.WorkerImage
	}
	// PR-open approval gate (B5): the project override wins, else the global
	// default. The worker gates the PR (pushes the branch, parks the task) when
	// this is true; the orchestrator opens the PR on approval.
	requirePRApproval := r.GlobalRequirePRApproval
	if jc.RequirePRApproval.Valid {
		requirePRApproval = jc.RequirePRApproval.Bool
	}
	perJob := map[string]string{
		"JOB_ID":         jc.JobID.String(),
		"TASK_ID":        jc.TaskID.String(),
		"ISSUE_NUMBER":   strconv.Itoa(jc.IssueNumber),
		"PHASE":          jobPhaseRun,
		"WORKDIR":        "/workspace/repo",
		"REPO_OWNER":     owner,
		"REPO_NAME":      name,
		"TASK_BRANCH":    jc.Branch,
		"COMMIT_MESSAGE": fmt.Sprintf("agent-harness: resolve issue #%d", jc.IssueNumber),
		"PR_TITLE":       fmt.Sprintf("agent-harness: resolve issue #%d", jc.IssueNumber),
		"PR_BODY":        fmt.Sprintf("Automated change for issue #%d.\n\nCloses #%d", jc.IssueNumber, jc.IssueNumber),
		"WORKER_IMAGE":   workerImage,
		// Acceptance gate (projects.acceptance_checks). No global fallback: empty
		// means "no acceptance gate". Always set so the template's
		// ${ACCEPTANCE_COMMANDS} resolves — substitute() fails closed otherwise.
		"ACCEPTANCE_COMMANDS": jc.AcceptanceCommands,
		// PR-open approval gate (B5). Always set ("true"/"false") so the
		// template's ${REQUIRE_PR_APPROVAL} resolves — substitute() fails closed.
		"REQUIRE_PR_APPROVAL": strconv.FormatBool(requirePRApproval),
		// JOB_MODE tells the worker whether this is a normal agent run ("run") or
		// a verification Job ("verify", runs VERIFY_COMMAND only). Derived from the
		// job's kind; empty kind ⇒ "run".
		"JOB_MODE": jobMode(jc.Kind),
		// Opaque per-project verification command (projects.verify_command). Always
		// set so ${VERIFY_COMMAND} resolves; empty when the project has no gate.
		"VERIFY_COMMAND":        jc.VerifyCommand,
		"REVIEW_ROUND":          strconv.Itoa(jc.ReviewRound),
		"REVIEW_MIN_CONFIDENCE": formatReviewConfidence(jc.MinReviewConfidence),
	}
	for k, v := range perJob {
		vars[k] = v // per-job overrides any base value
	}
	if jc.CheckCommands != "" {
		vars["CHECK_COMMANDS"] = jc.CheckCommands // per-project checks override the global
	}
	if jc.FactorySmoke {
		vars["RUNTIME_ADAPTER"] = "stub"
		vars["CHECK_COMMANDS"] = ""
		vars["ALLOWED_TOOLS"] = ""
	}
	if _, ok := vars["BASE_BRANCH"]; !ok {
		vars["BASE_BRANCH"] = "main"
	}
	if vars["REVIEW_GIT_TOKEN_SECRET_NAME"] == "" {
		vars["REVIEW_GIT_TOKEN_SECRET_NAME"] = "reviewer-git-token"
	}
	if _, ok := vars["REVIEW_APP_ID"]; !ok {
		vars["REVIEW_APP_ID"] = ""
	}
	if _, ok := vars["REVIEW_APP_INSTALLATION_ID"]; !ok {
		vars["REVIEW_APP_INSTALLATION_ID"] = ""
	}
	// PROMPT is the A17 run prompt rendered with the context the dispatcher has
	// (issue number, repo, branch). The full-profile worker re-renders it with
	// the live issue title/body before invoking real Claude; the stub ignores it.
	vars["PROMPT"] = defaultRunPrompt(jc, vars["BASE_BRANCH"])

	rendered, err := substitute(r.Template, vars)
	if err != nil {
		return nil, err
	}

	var job batchv1.Job
	if err := yaml.UnmarshalStrict(rendered, &job); err != nil {
		return nil, fmt.Errorf("dispatcher: decode rendered Job: %w", err)
	}

	if jc.Namespace != "" {
		job.Namespace = jc.Namespace
	}
	if r.RuntimeAuth == config.RuntimeAuthAPIKey {
		anthropicSecret := r.AnthropicSecretName
		if r.Base["RUNTIME_ADAPTER"] == string(config.RuntimeAdapterCodex) {
			// A codex worker authenticates through CODEX_AUTH_FILE, not an
			// Anthropic API key. Strip the host-mount wiring but do not mount
			// an unrelated Anthropic secret.
			anthropicSecret = ""
		}
		applyAPIKeyAuth(&job, anthropicSecret)
	}
	// Inject the project's opaque extra_env (e.g. a human-provisioned resource
	// endpoint) onto the worker container(s). The harness never interprets these.
	if err := applyExtraEnv(&job, jc.ExtraEnv); err != nil {
		return nil, err
	}
	// Pin policy metadata after extra_env so project configuration cannot
	// replace the dispatch epoch or hide a Job from fleet cleanup.
	if jc.Kind == "review" {
		// A reviewer Job must not receive the authoring push token when a
		// dedicated reviewer identity is configured. The template's optional
		// REVIEW_GIT_TOKEN remains the explicit fallback.
		applyReviewCredential(&job, vars["REVIEW_GIT_TOKEN_SECRET_NAME"])
	}
	if job.Labels == nil {
		job.Labels = map[string]string{}
	}
	job.Labels["app.kubernetes.io/name"] = "worker"
	job.Labels["app.kubernetes.io/part-of"] = "software-factory"
	job.Labels["app.kubernetes.io/component"] = "worker"
	if job.Spec.Template.Labels == nil {
		job.Spec.Template.Labels = map[string]string{}
	}
	job.Spec.Template.Labels["app.kubernetes.io/name"] = "worker"
	job.Spec.Template.Labels["app.kubernetes.io/part-of"] = "software-factory"
	job.Spec.Template.Labels["app.kubernetes.io/component"] = "worker"
	for i := range job.Spec.Template.Spec.Containers {
		c := &job.Spec.Template.Spec.Containers[i]
		env := c.Env[:0]
		for _, e := range c.Env {
			if e.Name != "FACTORY_STOP_EPOCH" {
				env = append(env, e)
			}
		}
		c.Env = append(env, corev1.EnvVar{Name: "FACTORY_STOP_EPOCH", Value: strconv.FormatInt(jc.SafetyEpoch, 10)})
	}
	return &job, nil
}

// jobMode maps a job's kind to the worker's JOB_MODE env. Empty kind (legacy /
// default) is a normal agent run.
func jobMode(kind string) string {
	switch kind {
	case "verify", "review":
		return kind
	}
	return "run"
}

func formatReviewConfidence(v float64) string {
	if v <= 0 || v > 1 {
		v = 0.8
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// applyReviewCredential points GIT_TOKEN at the reviewer identity secret for
// kind='review' Jobs. The optional secret keeps a deployment without a separate
// reviewer identity runnable; the worker then falls back explicitly.
func applyReviewCredential(job *batchv1.Job, secretName string) {
	if strings.TrimSpace(secretName) == "" {
		return
	}
	for i := range job.Spec.Template.Spec.Containers {
		for j := range job.Spec.Template.Spec.Containers[i].Env {
			e := &job.Spec.Template.Spec.Containers[i].Env[j]
			if e.Name == "GIT_TOKEN" && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				e.ValueFrom.SecretKeyRef.Name = secretName
				optional := true
				e.ValueFrom.SecretKeyRef.Optional = &optional
			}
		}
	}
}

// applyExtraEnv parses the opaque per-project extra_env JSON object
// ({"KEY":"VALUE"}) and appends each entry as an env var to every container in
// the Job. Empty is a no-op. A malformed value fails the render (fail closed,
// like substitute) so the operator fixes the project config rather than the Job
// silently running without the env it needs. Keys are applied in sorted order
// for deterministic output.
func applyExtraEnv(job *batchv1.Job, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return fmt.Errorf("dispatcher: parse extra_env: %w", err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		// Project env can add resource endpoints, but cannot replace policy,
		// credential routing or any template-owned worker configuration.
		if strings.HasPrefix(k, "FACTORY_") || strings.HasPrefix(k, "LD_") || k == "DATABASE_URL" || k == "PATH" || k == "HOME" || k == "BASH_ENV" || k == "ENV" || k == "NODE_OPTIONS" || k == "PYTHONPATH" {
			return fmt.Errorf("dispatcher: extra_env key %q is reserved", k)
		}
		for _, c := range job.Spec.Template.Spec.Containers {
			for _, e := range c.Env {
				if e.Name == k {
					return fmt.Errorf("dispatcher: extra_env key %q is reserved", k)
				}
			}
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	spec := &job.Spec.Template.Spec
	for i := range spec.Containers {
		for _, k := range keys {
			spec.Containers[i].Env = append(spec.Containers[i].Env, corev1.EnvVar{Name: k, Value: m[k]})
		}
	}
	return nil
}

// substitute replaces every ${VAR} with vars[VAR], returning an error listing
// any placeholders with no supplied value (fail closed).
func substitute(tmpl []byte, vars map[string]string) ([]byte, error) {
	missing := map[string]bool{}
	out := placeholderRe.ReplaceAllFunc(tmpl, func(m []byte) []byte {
		key := string(placeholderRe.FindSubmatch(m)[1])
		v, ok := vars[key]
		if !ok {
			missing[key] = true
			return m
		}
		return []byte(v)
	})
	if len(missing) > 0 {
		keys := make([]string, 0, len(missing))
		for k := range missing {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("dispatcher: unset template vars: %s", strings.Join(keys, ", "))
	}
	return out, nil
}

// applyAPIKeyAuth removes the host-mount fallback wiring (the copy-creds
// initContainer, the host-claude hostPath + creds emptyDir volumes, and the
// worker's creds mount) and injects ANTHROPIC_API_KEY from the named secret,
// matching the job.yaml header note for the default apikey path.
func applyAPIKeyAuth(job *batchv1.Job, anthropicSecret string) {
	spec := &job.Spec.Template.Spec

	spec.InitContainers = dropInitContainers(spec.InitContainers, copyCredsInit)
	spec.Volumes = dropVolumes(spec.Volumes, hostClaudeVolume, credsVolume)
	for i := range spec.Containers {
		spec.Containers[i].VolumeMounts = dropMounts(spec.Containers[i].VolumeMounts, credsVolume)
		if anthropicSecret != "" {
			spec.Containers[i].Env = append(spec.Containers[i].Env, corev1.EnvVar{
				Name: "ANTHROPIC_API_KEY",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: anthropicSecret},
						Key:                  "ANTHROPIC_API_KEY",
					},
				},
			})
		}
	}
}

func dropInitContainers(in []corev1.Container, name string) []corev1.Container {
	out := in[:0:0]
	for _, c := range in {
		if c.Name != name {
			out = append(out, c)
		}
	}
	return out
}

func dropVolumes(in []corev1.Volume, names ...string) []corev1.Volume {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	out := in[:0:0]
	for _, v := range in {
		if !drop[v.Name] {
			out = append(out, v)
		}
	}
	return out
}

func dropMounts(in []corev1.VolumeMount, name string) []corev1.VolumeMount {
	out := in[:0:0]
	for _, m := range in {
		if m.Name != name {
			out = append(out, m)
		}
	}
	return out
}

// defaultRunPrompt renders the A17 run prompt (prompts/run.md) with the context
// the dispatcher knows. Issue title/body are unavailable here (not stored on the
// task), so the prompt's no-body fallback applies; the full-profile worker
// re-renders with the live issue content (cmd/worker), and the stub path ignores
// PROMPT entirely.
func defaultRunPrompt(jc JobContext, baseBranch string) string {
	return prompts.RenderRun(prompts.RunData{
		IssueNumber:  jc.IssueNumber,
		RepoFullName: jc.RepoFullName,
		Branch:       jc.Branch,
		BaseBranch:   baseBranch,
	})
}

// renderIsolatedSmoke deliberately has no repository checkout, platform secret,
// host credential mount or Kubernetes API token. The sole bearer credential
// can only validate and finish this exact no-external-tools smoke Job.
func (r *Renderer) renderIsolatedSmoke(jc JobContext) (*batchv1.Job, error) {
	u, err := url.Parse(jc.BrokerURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("dispatcher: valid deployment broker URL required")
	}
	g := jc.SmokeGrant
	if g.Epoch != jc.SafetyEpoch || g.Scope.JobID != jc.JobID || g.Scope.Namespace != jc.Namespace || g.Scope.Repo != jc.RepoFullName || g.Scope.Branch != jc.Branch || g.Token == "" {
		return nil, fmt.Errorf("dispatcher: smoke grant scope mismatch")
	}
	scope, err := json.Marshal(g.Scope)
	if err != nil {
		return nil, err
	}
	no := false
	nonroot := true
	uid := int64(65532)
	deadline := int64(60)
	ttl := int32(300)
	labels := map[string]string{"app.kubernetes.io/name": "worker", "app.kubernetes.io/part-of": "software-factory", "app.kubernetes.io/component": "worker"}
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "worker-" + jc.JobID.String(), Namespace: jc.Namespace, Labels: labels}, Spec: batchv1.JobSpec{BackoffLimit: ptrInt32(0), ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{AutomountServiceAccountToken: &no, RestartPolicy: corev1.RestartPolicyNever, SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &nonroot, RunAsUser: &uid}, Containers: []corev1.Container{{Name: "worker", Image: r.WorkerImage, Command: []string{"/usr/local/bin/worker"}, SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &nonroot, Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}, Env: []corev1.EnvVar{{Name: "FACTORY_SMOKE_BROKER_URL", Value: strings.TrimRight(jc.BrokerURL, "/")}, {Name: "FACTORY_SMOKE_GRANT", Value: g.Token}, {Name: "FACTORY_SMOKE_SCOPE", Value: string(scope)}}}}}}}}, nil
}
func ptrInt32(v int32) *int32 { return &v }
