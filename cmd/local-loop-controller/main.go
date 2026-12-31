// Command local-loop-controller runs the two-stage local example in a dedicated
// namespace and database. The production reconciler owns task state, and the
// production dispatcher handles leases, fleet epochs and Kubernetes creates.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	"github.com/ibrahiem9/software-factory-public/internal/migrations"
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
	_ "github.com/lib/pq"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const namespace = "factory-example"

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type renderer struct {
	base dispatcher.Renderer
	run  uuid.UUID
}

func (r renderer) Render(j dispatcher.JobContext) (*batchv1.Job, error) {
	if j.Namespace != namespace || j.RepoFullName != "local-loop/"+r.run.String() ||
		j.FactorySmoke || j.ExtraEnv != "" || j.WorkerImage != "" {
		return nil, errors.New("job outside local example profile")
	}
	expectedRepo := os.Getenv("EXAMPLE_GITHUB_REPO")
	if !repoPattern.MatchString(expectedRepo) {
		return nil, errors.New("EXAMPLE_GITHUB_REPO must be set to a private owner/repo")
	}
	role, ok := map[int]string{1: "build", 2: "browser"}[j.IssueNumber]
	if !ok {
		return nil, fmt.Errorf("unknown example stage %d", j.IssueNumber)
	}
	job, err := r.base.Render(j)
	if err != nil {
		return nil, err
	}
	container := &job.Spec.Template.Spec.Containers[0]
	container.Args = []string{role}
	container.Env = append(container.Env, corev1.EnvVar{Name: "EXPECTED_GITHUB_REPO", Value: expectedRepo})
	if role == "browser" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "BROWSER_TOKEN", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "loop-browser-" + r.run.String()}, Key: "token"},
		}})
	}
	return job, nil
}

type controller struct {
	db        *sql.DB
	api       *dispatcher.ClientsetJobCreator
	dispatch  *dispatcher.Dispatcher
	reconcile *orchestrator.Reconciler
	store     *orchestrator.PGStore
	leader    *dispatcher.Leadership
	project   orchestrator.Project
}

// observe records the actual Job condition, leaving task transitions to ReconcileOnce.
// Holding the fleet row lock fences the observation against concurrent stop/resume.
func (c *controller) observe(ctx context.Context, task uuid.UUID) error {
	var jobID uuid.UUID
	var state string
	if err := c.db.QueryRowContext(ctx, "SELECT id,status FROM jobs WHERE task_id=$1 ORDER BY created_at DESC LIMIT 1", task).Scan(&jobID, &state); err != nil {
		return err
	}
	if state != "leased" && state != "running" {
		return nil
	}
	job, err := c.api.Client.BatchV1().Jobs(namespace).Get(ctx, "worker-"+jobID.String(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Labels["loop-run"] != c.project.ID.String() {
		return errors.New("observed Job belongs to another run")
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		status, result := "", ""
		switch condition.Type {
		case batchv1.JobComplete:
			status, result = "succeeded", "completed"
		case batchv1.JobFailed:
			status, result = "failed", "blocked"
		default:
			continue
		}
		_, err := c.db.ExecContext(ctx, `UPDATE jobs SET status=$2,result_code=$3,completed_at=now()
			WHERE id=$1 AND status IN ('leased','running') AND safety_epoch=(
			 SELECT epoch FROM fleet_safety WHERE singleton=true AND NOT stopped FOR SHARE)`, jobID, status, result)
		if err == nil {
			slog.Info("observed worker", "job", job.Name, "uid", job.UID, "result", result)
		}
		return err
	}
	return nil
}

func (c *controller) stage(ctx context.Context, number int, title string) error {
	issue := orchestrator.IssueRef{Number: number, Title: title}
	task, err := c.store.CreateTask(ctx, c.project, issue, orchestrator.BranchName(issue), "stub", false)
	if err != nil {
		return err
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if !c.leader.Healthy(ctx) {
			return errors.New("lost dispatcher leadership")
		}
		if _, err = c.dispatch.DispatchOnce(ctx); err != nil {
			return err
		}
		if err = c.observe(ctx, task.TaskID); err != nil {
			return err
		}
		if _, err = c.reconcile.ReconcileOnce(ctx); err != nil {
			return err
		}
		var state string
		if err = c.db.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id=$1", task.TaskID).Scan(&state); err != nil {
			return err
		}
		switch state {
		case "completed":
			slog.Info("stage complete", "stage", title, "task_id", task.TaskID)
			return nil
		case "queued", "in_progress":
		default:
			return fmt.Errorf("stage %s task %s ended in %s", title, task.TaskID, state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func connectDB(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		err = db.PingContext(ctx)
		if err == nil {
			return db, nil
		}
		if time.Now().After(deadline) {
			db.Close()
			return nil, fmt.Errorf("connect postgres: %w", err)
		}
		select {
		case <-ctx.Done():
			db.Close()
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func waitForKubernetesAPI(ctx context.Context, api *dispatcher.ClientsetJobCreator) error {
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, err := api.Client.BatchV1().Jobs(namespace).Get(ctx, "loop-api-preflight", metav1.GetOptions{})
		if err == nil || apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsForbidden(err) || time.Now().After(deadline) {
			return fmt.Errorf("reach kubernetes API: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func run(ctx context.Context) error {
	id, err := uuid.Parse(os.Getenv("RUN_ID"))
	if err != nil || id == uuid.Nil {
		return errors.New("RUN_ID must be a UUID")
	}
	if os.Getenv("POD_NAMESPACE") != namespace {
		return fmt.Errorf("local example requires namespace %s", namespace)
	}
	image, dsn := os.Getenv("WORKER_IMAGE"), os.Getenv("DATABASE_URL")
	if image == "" || dsn == "" {
		return errors.New("WORKER_IMAGE and DATABASE_URL are required")
	}
	db, err := connectDB(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	var name string
	if err := db.QueryRowContext(ctx, "SELECT current_database()").Scan(&name); err != nil {
		return err
	}
	if name != "software_factory_example" {
		return errors.New("requires dedicated database software_factory_example")
	}
	m, err := migrations.New("/migrations", dsn)
	if err != nil {
		return errors.New("open example migrations failed")
	}
	err = m.Up()
	srcErr, dbErr := m.Close()
	if err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("migrate: %w", err)
	}
	if srcErr != nil || dbErr != nil {
		return errors.Join(srcErr, dbErr)
	}

	leader, err := dispatcher.AcquireLeadership(ctx, db)
	if err != nil {
		return err
	}
	if leader == nil {
		return errors.New("another local example controller is active")
	}
	defer leader.Release(context.Background())
	gate := &safety.PGStore{DB: db}
	ctx, err = safetycontext.Pin(ctx, gate)
	if err != nil {
		return err
	}
	api, err := dispatcher.NewInClusterCreator()
	if err != nil {
		return err
	}
	if err := waitForKubernetesAPI(ctx, api); err != nil {
		return err
	}
	template, err := os.ReadFile("/example/job.yaml")
	if err != nil {
		return err
	}
	project := orchestrator.Project{ID: id, RepoFullName: "local-loop/" + id.String(), Namespace: namespace}
	if _, err = db.ExecContext(ctx, "INSERT INTO projects(id,repo_full_name,namespace) VALUES($1,$2,$3) ON CONFLICT(id) DO NOTHING", id, project.RepoFullName, namespace); err != nil {
		return err
	}
	store := orchestrator.NewPGStore(db)
	c := controller{db: db, api: api, project: project, store: store, leader: leader,
		dispatch:  &dispatcher.Dispatcher{Store: dispatcher.NewPGStore(db), Safety: gate, Broker: gate, Owner: "loop-" + id.String(), Creator: api, Renderer: renderer{base: dispatcher.Renderer{Template: template, WorkerImage: image}, run: id}, Log: slog.Default(), MaxBatch: 1},
		reconcile: &orchestrator.Reconciler{Store: store, Safety: gate, Log: slog.Default()},
	}
	if err := c.stage(ctx, 1, "Build from the technical document"); err != nil {
		return err
	}
	return c.stage(ctx, 2, "Verify the handoff in Chromium")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	if err := run(ctx); err != nil {
		slog.Error("local loop stopped", "error", err)
		os.Exit(1)
	}
}
