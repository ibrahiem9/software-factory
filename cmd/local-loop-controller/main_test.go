package main

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/dispatcher"
)

func TestLocalWorkerIsolationAndStageCredentials(t *testing.T) {
	t.Setenv("EXAMPLE_GITHUB_REPO", "acme/widgets")
	tmpl, err := os.ReadFile("../../examples/local-loop/job.yaml")
	if err != nil {
		t.Fatal(err)
	}
	run := uuid.New()
	r := renderer{base: dispatcher.Renderer{Template: tmpl, WorkerImage: "example:local"}, run: run}
	j := dispatcher.JobContext{JobID: uuid.New(), TaskID: uuid.New(), Namespace: namespace, RepoFullName: "local-loop/" + run.String(), SafetyEpoch: 1}
	for i, mode := range []string{"build", "browser"} {
		j.IssueNumber = i + 1
		job, err := r.Render(j)
		if err != nil {
			t.Fatal(err)
		}
		spec := job.Spec.Template.Spec
		if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || !*spec.SecurityContext.RunAsNonRoot || spec.SecurityContext.SeccompProfile.Type != "RuntimeDefault" {
			t.Fatal("Pod sandbox settings missing")
		}
		c := spec.Containers[0]
		if !*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation || c.Args[0] != mode {
			t.Fatalf("invalid worker profile %s", mode)
		}
		if job.Namespace != namespace || job.Spec.Template.Labels["loop-run"] != run.String() {
			t.Fatal("unexpected worker identity")
		}
		repoEnv := ""
		for _, env := range c.Env {
			if env.Name == "EXPECTED_GITHUB_REPO" {
				repoEnv = env.Value
			}
		}
		if repoEnv != "acme/widgets" {
			t.Fatalf("missing expected repository env on %s", mode)
		}
		credentialRefs := map[string]string{}
		for _, env := range c.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
				credentialRefs[env.Name] = env.ValueFrom.SecretKeyRef.Name
			}
		}
		if credentialRefs["DATABASE_URL"] != "loop-worker-db-"+run.String() {
			t.Fatal("incorrect DB role")
		}
		want := 1
		if mode == "browser" {
			want = 2
			if credentialRefs["BROWSER_TOKEN"] != "loop-browser-"+run.String() {
				t.Fatal("incorrect fixture credential")
			}
		}
		if len(credentialRefs) != want {
			t.Fatalf("unexpected secret on %s", mode)
		}
	}
	j.ExtraEnv = `{"DATABASE_URL":"other"}`
	if _, err := r.Render(j); err == nil {
		t.Fatal("accepted override of worker DSN")
	}
	j.ExtraEnv = ""
	j.RepoFullName = "local-loop/" + uuid.NewString()
	if _, err := r.Render(j); err == nil {
		t.Fatal("accepted job from another run")
	}
	j.RepoFullName = "local-loop/" + run.String()
	t.Setenv("EXAMPLE_GITHUB_REPO", "")
	if _, err := r.Render(j); err == nil {
		t.Fatal("accepted missing EXAMPLE_GITHUB_REPO")
	}
}
