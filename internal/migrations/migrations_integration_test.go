//go:build integration

// Integration test for the Phase A schema migration.
//
// Requires an ephemeral Postgres reachable via the PGTEST_DSN env var, e.g.:
//
//	docker run --rm -d --name pgtest -p 5432:5432 -e POSTGRES_PASSWORD=pw postgres:16
//	PGTEST_DSN='postgres://postgres:pw@localhost:5432/postgres?sslmode=disable' \
//	    go test -tags=integration -run TestMigrate ./internal/migrations/...
//
// Run via: make test-integration (Phase A goal: wire this into the smoke loop).
package migrations_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/lib/pq"

	mig "github.com/ibrahiem9/software-factory-public/internal/migrations"
)

// expectedTables is the current full schema set, alphabetised. It includes the
// original Phase A tables plus the F2/F3/F4/F5 and review-workflow additions.
var expectedTables = []string{
	"artifacts",
	"audit_events",
	"capability_grants",
	"checkpoints",
	"factory_intakes",
	"factory_plan_edges",
	"factory_plan_issues",
	"factory_plans",
	"factory_review_evidence",
	"fleet_dispatch_intents",
	"fleet_pod_terminations",
	"fleet_safety",
	"fleet_safety_events",
	"git_provider_installations",
	"handoffs",
	"jobs",
	"projects",
	"session_usage",
	"sessions",
	"task_reviews",
	"tasks",
}

func migrationsDir(t *testing.T) string {
	t.Helper()
	// This test file lives at internal/migrations/. Migrations are at local/migrations/.
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Join(filepath.Dir(here), "..", "..")
	dir, err := filepath.Abs(filepath.Join(repoRoot, "local", "migrations"))
	if err != nil {
		t.Fatalf("abs migrations dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "000001_init.up.sql")); err != nil {
		t.Fatalf("migrations dir missing 000001_init.up.sql: %v", err)
	}
	return dir
}

func TestMigrate_UpDown(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatalf("db.Ping: %v", err)
	}

	dir := migrationsDir(t)

	// Up
	mUp, err := mig.New(dir, dsn)
	if err != nil {
		t.Fatalf("New (up): %v", err)
	}
	if err := mUp.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("Up: %v", err)
	}
	if srcErr, dbErr := mUp.Close(); srcErr != nil || dbErr != nil {
		t.Fatalf("Close after up: srcErr=%v dbErr=%v", srcErr, dbErr)
	}

	// Assert all 10 tables exist in the public schema.
	got := listTables(t, db)
	if !equalStringSlices(got, expectedTables) {
		t.Fatalf("tables after up:\n  got:  %v\n  want: %v", got, expectedTables)
	}

	// Down
	mDown, err := mig.New(dir, dsn)
	if err != nil {
		t.Fatalf("New (down): %v", err)
	}
	if err := mDown.Down(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("Down: %v", err)
	}
	if srcErr, dbErr := mDown.Close(); srcErr != nil || dbErr != nil {
		t.Fatalf("Close after down: srcErr=%v dbErr=%v", srcErr, dbErr)
	}

	// Assert no Phase A tables remain. (schema_migrations may persist; that's fine.)
	remaining := listTables(t, db)
	for _, name := range expectedTables {
		if contains(remaining, name) {
			t.Errorf("table %q still present after down migration", name)
		}
	}

	// set_updated_at function should also be gone.
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_proc WHERE proname = 'set_updated_at'`).Scan(&n); err != nil {
		t.Fatalf("query pg_proc: %v", err)
	}
	if n != 0 {
		t.Errorf("set_updated_at function still present after down; count=%d", n)
	}
}

func listTables(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`
		SELECT table_name
		FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
		  AND table_name <> 'schema_migrations'
		ORDER BY table_name
	`)
	if err != nil {
		t.Fatalf("query tables: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
