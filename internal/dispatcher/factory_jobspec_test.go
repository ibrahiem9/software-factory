package dispatcher_test

import (
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
)

func TestRenderFactorySmokePinsRuntimeAndDropsProjectOverrides(t *testing.T) {
	base := deploymentBaseVars()
	base["RUNTIME_ADAPTER"] = "claude"
	base["CHECK_COMMANDS"] = "run-global-command"
	base["VERIFY_COMMAND"] = "run-global-verify"
	base["ACCEPTANCE_COMMANDS"] = "run-global-acceptance"
	base["JOB_MODE"] = "verify"
	renderer := &disp.Renderer{Template: workerTemplate(t), WorkerImage: "controlled-worker:stub", Base: base, RuntimeAuth: config.RuntimeAuthAPIKey}
	jc := testJobContext()
	jc.FactorySmoke = true
	jc.SafetyEpoch = 1
	jc.BrokerURL = "http://broker.local"
	jc.SmokeGrant = &safety.Grant{Token: "bounded-smoke-token", Epoch: 1, Scope: safety.Scope{JobID: jc.JobID, Repo: jc.RepoFullName, Branch: jc.Branch, Namespace: jc.Namespace, Profile: "stub-smoke", Tool: "stub", Destination: "local", MaxDurationSeconds: 60}}
	jc.WorkerImage = "untrusted-worker:latest"
	jc.CheckCommands = "project-command"
	jc.AcceptanceCommands = "acceptance-command"
	jc.VerifyCommand = "verify-command"
	jc.Kind = "verify"
	jc.ExtraEnv = `{"RUNTIME_ADAPTER":"claude","CHECK_COMMANDS":"extra-command"}`
	job, err := renderer.Render(jc)
	if err != nil {
		t.Fatal(err)
	}
	container := job.Spec.Template.Spec.Containers[0]
	if container.Image != "controlled-worker:stub" {
		t.Fatalf("image=%s", container.Image)
	}
	if len(job.Spec.Template.Spec.Volumes) != 0 || len(job.Spec.Template.Spec.InitContainers) != 0 || len(container.VolumeMounts) != 0 {
		t.Fatal("isolated smoke mounts platform credentials")
	}
	if job.Spec.Template.Spec.AutomountServiceAccountToken == nil || *job.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatal("isolated smoke receives Kubernetes token")
	}
	if len(container.Env) != 3 {
		t.Fatalf("smoke env contains unexpected platform configuration: %+v", container.Env)
	}
	assertEnv(t, container, "FACTORY_SMOKE_GRANT", "bounded-smoke-token")
	for _, env := range container.Env {
		if env.ValueFrom != nil {
			t.Fatalf("smoke references platform secret: %s", env.Name)
		}
	}
}
func TestFactorySmokeRequiresGrant(t *testing.T) {
	jc := testJobContext()
	jc.FactorySmoke = true
	r := &disp.Renderer{}
	if _, err := r.Render(jc); err == nil {
		t.Fatal("factory job rendered without scoped grant")
	}
}
func TestRenderRejectsProjectPolicyOverrides(t *testing.T) {
	for _, key := range []string{"DATABASE_URL", "FACTORY_STOP_EPOCH", "GIT_TOKEN", "RUNTIME_ADAPTER", "PATH", "LD_PRELOAD"} {
		t.Run(key, func(t *testing.T) {
			jc := testJobContext()
			jc.SafetyEpoch = 7
			jc.ExtraEnv = `{"` + key + `":"override"}`
			r := &disp.Renderer{Template: workerTemplate(t), WorkerImage: "worker:local", Base: deploymentBaseVars(), RuntimeAuth: config.RuntimeAuthAPIKey}
			if _, err := r.Render(jc); err == nil {
				t.Fatal("project could override policy or credentials")
			}
		})
	}
	jc := testJobContext()
	jc.SafetyEpoch = 7
	r := &disp.Renderer{Template: workerTemplate(t), WorkerImage: "worker:local", Base: deploymentBaseVars(), RuntimeAuth: config.RuntimeAuthAPIKey}
	j, err := r.Render(jc)
	if err != nil {
		t.Fatal(err)
	}
	assertEnv(t, j.Spec.Template.Spec.Containers[0], "FACTORY_STOP_EPOCH", "7")
}
