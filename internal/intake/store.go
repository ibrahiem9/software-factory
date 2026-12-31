package intake

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

var ErrConflict = errors.New("project key/version already has different content or project configuration")
var ErrApprovalRequired = errors.New("new manifest version requires explicit operator approval")

type Record struct {
	ID             uuid.UUID     `json:"run_id"`
	ProjectID      uuid.UUID     `json:"project_id"`
	ProjectKey     string        `json:"project_key"`
	Version        int           `json:"version"`
	ManifestSHA    string        `json:"manifest_sha256"`
	ArtifactSHA    string        `json:"artifact_sha256"`
	ManifestURI    string        `json:"manifest_uri"`
	ArtifactURI    string        `json:"artifact_uri"`
	ManifestYAML   string        `json:"-"`
	RepoID         sql.NullInt64 `json:"-"`
	RepoReady      bool          `json:"-"`
	NamespaceReady bool          `json:"-"`
	Status         string        `json:"status"`
}

type Store interface {
	Lock(context.Context, string) (func(), error)
	Check(context.Context, Manifest, string, string, int) error
	Reserve(context.Context, Manifest, string, string, string, string, string) (Record, bool, error)
	Pending(context.Context) ([]Record, error)
	MarkRepo(context.Context, uuid.UUID, int64) error
	MarkNamespace(context.Context, uuid.UUID) error
	MarkReady(context.Context, uuid.UUID) error
}

type PGStore struct{ DB *sql.DB }

func (s *PGStore) Check(ctx context.Context, m Manifest, manifestSHA, raw string, approvedVersion int) error {
	var recordedSHA, recordedArtifact, recordedRaw string
	err := s.DB.QueryRowContext(ctx, `SELECT manifest_sha256, artifact_sha256, manifest_yaml FROM factory_intakes WHERE project_key=$1 AND manifest_version=$2`, m.ProjectKey, m.Version).Scan(&recordedSHA, &recordedArtifact, &recordedRaw)
	existingVersion := err == nil
	if err == nil && (recordedSHA != manifestSHA || recordedArtifact != m.ArtifactSHA256 || recordedRaw != raw) {
		return ErrConflict
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var repo, namespace string
	err = s.DB.QueryRowContext(ctx, `SELECT repo_full_name,namespace FROM projects WHERE factory_project_key=$1`, m.ProjectKey).Scan(&repo, &namespace)
	if err == nil && (repo != m.Repo || namespace != m.Namespace) {
		return ErrConflict
	}
	if err == nil && !existingVersion && approvedVersion != m.Version {
		return ErrApprovalRequired
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		var taken bool
		if err = s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE repo_full_name=$1 OR namespace=$2)`, m.Repo, m.Namespace).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrConflict
		}
	}
	return nil
}

func (s *PGStore) Lock(ctx context.Context, key string) (func(), error) {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 87))`, key); err != nil {
		conn.Close()
		return nil, err
	}
	return func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 87))`, key)
		_ = conn.Close()
	}, nil
}

func scanRecord(row interface{ Scan(...any) error }) (Record, error) {
	var r Record
	err := row.Scan(&r.ID, &r.ProjectID, &r.ProjectKey, &r.Version, &r.ManifestSHA, &r.ArtifactSHA, &r.ManifestURI, &r.ArtifactURI, &r.ManifestYAML, &r.RepoID, &r.RepoReady, &r.NamespaceReady, &r.Status)
	return r, err
}

const recordColumns = `id, project_id, project_key, manifest_version, manifest_sha256, artifact_sha256, manifest_uri, artifact_uri, manifest_yaml, repo_id, repo_ready, namespace_ready, status`

func (s *PGStore) Reserve(ctx context.Context, m Manifest, manifestSHA, manifestURI, artifactURI, raw, actor string) (Record, bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Record{}, false, err
	}
	defer tx.Rollback()
	// Serialize manifest-version changes with plan approval and factory leases.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88003)`); err != nil {
		return Record{}, false, err
	}

	if err := lockSafety(ctx, tx); err != nil {
		return Record{}, false, err
	}
	r, err := scanRecord(tx.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM factory_intakes WHERE project_key=$1 AND manifest_version=$2`, m.ProjectKey, m.Version))
	if err == nil {
		if r.ManifestSHA != manifestSHA || r.ArtifactSHA != m.ArtifactSHA256 || r.ManifestYAML != raw {
			return Record{}, false, ErrConflict
		}
		return r, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, err
	}
	projectID := uuid.New()
	var existingRepo, existingNamespace string
	err = tx.QueryRowContext(ctx, `SELECT id, repo_full_name, namespace FROM projects WHERE factory_project_key=$1 FOR UPDATE`, m.ProjectKey).Scan(&projectID, &existingRepo, &existingNamespace)
	if err == nil {
		if existingRepo != m.Repo || existingNamespace != m.Namespace {
			return Record{}, false, ErrConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO audit_events (id,actor,action,payload_jsonb) VALUES ($1,$2,'factory_manifest_version_approved',jsonb_build_object('project_key',$3::text,'version',$4::integer))`, uuid.New(), actor, m.ProjectKey, m.Version)
		if err != nil {
			return Record{}, false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE projects SET daily_budget_usd=$2, run_budget_usd=$3, max_concurrent_jobs=$4 WHERE id=$1`, projectID, m.DailyBudgetUSD, m.RunBudgetUSD, m.MaxConcurrentJobs)
		if err != nil {
			return Record{}, false, err
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		var conflict bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE repo_full_name=$1 OR namespace=$2)`, m.Repo, m.Namespace).Scan(&conflict); err != nil {
			return Record{}, false, err
		}
		if conflict {
			return Record{}, false, ErrConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO projects (id,repo_full_name,namespace,daily_budget_usd,run_budget_usd,max_concurrent_jobs,factory_project_key) VALUES ($1,$2,$3,$4,$5,$6,$7)`, projectID, m.Repo, m.Namespace, m.DailyBudgetUSD, m.RunBudgetUSD, m.MaxConcurrentJobs, m.ProjectKey)
		if err != nil {
			return Record{}, false, fmt.Errorf("reserve project: %w", err)
		}
	} else {
		return Record{}, false, err
	}
	r = Record{ID: uuid.New(), ProjectID: projectID, ProjectKey: m.ProjectKey, Version: m.Version, ManifestSHA: manifestSHA, ArtifactSHA: m.ArtifactSHA256, ManifestURI: manifestURI, ArtifactURI: artifactURI, ManifestYAML: raw, Status: "validated"}
	_, err = tx.ExecContext(ctx, `INSERT INTO factory_intakes (id,project_id,project_key,manifest_version,manifest_sha256,artifact_sha256,manifest_uri,artifact_uri,manifest_yaml) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, r.ID, r.ProjectID, r.ProjectKey, r.Version, r.ManifestSHA, r.ArtifactSHA, r.ManifestURI, r.ArtifactURI, r.ManifestYAML)
	if err != nil {
		return Record{}, false, fmt.Errorf("reserve intake: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events (id, actor, action, payload_jsonb) VALUES ($1,$2,$3,jsonb_build_object('run_id',$4::text,'project_key',$5::text,'version',$6::integer,'artifact_sha256',$7::text,'plan_approver',$8::text))`, uuid.New(), actor, "factory_intake_validated", r.ID.String(), m.ProjectKey, m.Version, m.ArtifactSHA256, m.PlanApprover)
	if err != nil {
		return Record{}, false, err
	}
	return r, true, tx.Commit()
}

func (s *PGStore) Pending(ctx context.Context) ([]Record, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+recordColumns+` FROM factory_intakes WHERE status <> 'ready' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PGStore) MarkRepo(ctx context.Context, id uuid.UUID, repoID int64) error {
	result, err := s.DB.ExecContext(ctx, `UPDATE factory_intakes SET repo_id=$2,repo_ready=true WHERE id=$1 AND (repo_id IS NULL OR repo_id=$2)`, id, repoID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
func (s *PGStore) MarkNamespace(ctx context.Context, id uuid.UUID) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE factory_intakes SET namespace_ready=true WHERE id=$1`, id)
	return err
}
func (s *PGStore) MarkReady(ctx context.Context, id uuid.UUID) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockSafety(ctx, tx); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE factory_intakes SET status='ready' WHERE id=$1 AND repo_ready AND namespace_ready AND status <> 'ready'`, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var status string
		if err = tx.QueryRowContext(ctx, `SELECT status FROM factory_intakes WHERE id=$1`, id).Scan(&status); err != nil {
			return err
		}
		if status != "ready" {
			return errors.New("intake provisioning steps are incomplete")
		}
		return tx.Commit()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events (id,actor,action,payload_jsonb) VALUES ($1,'orchestrator','factory_intake_ready',jsonb_build_object('run_id',$2::text))`, uuid.New(), id.String())
	if err != nil {
		return err
	}
	return tx.Commit()
}
