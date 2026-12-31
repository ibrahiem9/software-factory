// Package migrations provides a small helper for driving the Phase A SQL
// migrations (committed at local/migrations/) through golang-migrate.
//
// Production paths apply migrations via the K8s Job at
// local/manifests/platform/migrate-job.yaml. This package exists for the
// integration test (up→down on an ephemeral Postgres) and future in-process
// callers (e.g., harness bootstrap).
package migrations

import (
	"fmt"

	"github.com/golang-migrate/migrate/v4"

	// Register the postgres database driver for migrate.New.
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	// Register the file:// source driver.
	_ "github.com/golang-migrate/migrate/v4/source/file"
)

// New builds a *migrate.Migrate bound to a file:// source and the given DSN.
// dir should be an absolute path to a directory containing the .sql migration
// files (typically the repo's local/migrations/). Caller owns Close().
func New(dir, dsn string) (*migrate.Migrate, error) {
	sourceURL := "file://" + dir
	m, err := migrate.New(sourceURL, dsn)
	if err != nil {
		return nil, fmt.Errorf("migrations: migrate.New(%q): %w", sourceURL, err)
	}
	return m, nil
}
