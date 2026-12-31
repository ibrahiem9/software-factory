package intake_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ibrahiem9/software-factory-public/internal/intake"
	"github.com/ibrahiem9/software-factory-public/internal/migrations"
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
)

func TestPGIntakeReplay(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set")
	}
	_, here, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(here), "..", "..", "local", "migrations")
	mig, err := migrations.New(dir, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err = mig.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	_, _ = mig.Close()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &intake.PGStore{DB: db}
	ctx := context.Background()
	key := "test-" + strings.ReplaceAll(uuid.NewString()[:18], "-", "")
	m := intake.Manifest{ProjectKey: key, Version: 1, Repo: "acme/" + key, Namespace: "factory-" + key, ArtifactSHA256: strings.Repeat("a", 64), DailyBudgetUSD: 20, RunBudgetUSD: 40, MaxConcurrentJobs: 2, PlanApprover: "operator1"}
	unlock, err := store.Lock(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err = store.Check(ctx, m, "manifest-hash", "manifest", 0); err != nil {
		t.Fatal(err)
	}
	first, created, err := store.Reserve(ctx, m, "manifest-hash", "s3://test/manifest", "s3://test/artifact", "manifest", "operator1")
	if err != nil || !created {
		t.Fatalf("first reservation: %+v %v %v", first, created, err)
	}
	if _, err := orchestrator.NewPGStore(db).ProjectByRepo(ctx, m.Repo); !errors.Is(err, orchestrator.ErrProjectNotFound) {
		t.Fatalf("factory project reached legacy task ingress: %v", err)
	}
	second, created, err := store.Reserve(ctx, m, "manifest-hash", "s3://test/manifest", "s3://test/artifact", "manifest", "operator1")
	if err != nil || created || first.ID != second.ID || first.ProjectID != second.ProjectID {
		t.Fatalf("replay reservation: %+v %v %v", second, created, err)
	}
	if err = store.Check(ctx, m, "different", "changed", 0); !errors.Is(err, intake.ErrConflict) {
		t.Fatalf("changed manifest: %v", err)
	}
	if err = store.MarkRepo(ctx, first.ID, 42); err != nil {
		t.Fatal(err)
	}
	if err = store.MarkNamespace(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.MarkReady(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.MarkReady(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action='factory_intake_ready' AND payload_jsonb->>'run_id'=$1`, first.ID.String()).Scan(&count); err != nil || count != 1 {
		t.Fatalf("ready audit count=%d err=%v", count, err)
	}
	m.Version = 2
	if err = store.Check(ctx, m, "next-hash", "next", 0); !errors.Is(err, intake.ErrApprovalRequired) {
		t.Fatalf("new version without approval: %v", err)
	}
	if err = store.Check(ctx, m, "next-hash", "next", 2); err != nil {
		t.Fatal(err)
	}
	next, created, err := store.Reserve(ctx, m, "next-hash", "s3://test/next", "s3://test/artifact", "next", "operator1")
	if err != nil || !created || next.ProjectID != first.ProjectID || next.ID == first.ID {
		t.Fatalf("new version: %+v %v %v", next, created, err)
	}
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action='factory_manifest_version_approved' AND actor='operator1' AND payload_jsonb->>'project_key'=$1`, key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("version approval audit count=%d err=%v", count, err)
	}
}
