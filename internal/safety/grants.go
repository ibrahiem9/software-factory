package safety

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Scope is exact, immutable and matched again on every broker use. It is not
// inferred from issue text. Only the no-external-tools stub profile is enabled
// until provider-specific short-lived issuance and revocation are implemented.
type Scope struct {
	JobID              uuid.UUID `json:"job_id"`
	Profile            string    `json:"profile"`
	Repo               string    `json:"repo"`
	Branch             string    `json:"branch"`
	Namespace          string    `json:"namespace"`
	Tool               string    `json:"tool"`
	Destination        string    `json:"destination"`
	MaxCostCents       int64     `json:"max_cost_cents"`
	MaxDurationSeconds int       `json:"max_duration_seconds"`
}
type Grant struct {
	ID        uuid.UUID `json:"id"`
	Token     string    `json:"token,omitempty"`
	Epoch     int64     `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
	Scope     Scope     `json:"scope"`
}

func (s Scope) valid() bool {
	return s.JobID != uuid.Nil && s.Profile == "stub-smoke" && strings.Count(s.Repo, "/") == 1 && s.Branch != "" && s.Namespace != "" && s.Tool == "stub" && s.Destination == "local" && s.MaxCostCents == 0 && s.MaxDurationSeconds > 0 && s.MaxDurationSeconds <= 300
}
func tokenDigest(token string) string {
	s := sha256.Sum256([]byte(token))
	return hex.EncodeToString(s[:])
}
func checkJob(ctx context.Context, tx *sql.Tx, scope Scope, epoch int64) error {
	var repo, branch, ns, runtime, status string
	var jobEpoch int64
	err := tx.QueryRowContext(ctx, `SELECT p.repo_full_name,t.branch_name,p.namespace,j.runtime_type,j.status,j.safety_epoch FROM jobs j JOIN tasks t ON t.id=j.task_id JOIN projects p ON p.id=t.project_id WHERE j.id=$1 FOR SHARE OF j`, scope.JobID).Scan(&repo, &branch, &ns, &runtime, &status, &jobEpoch)
	if err != nil {
		return fmt.Errorf("%w: job unavailable", ErrDenied)
	}
	if repo != scope.Repo || branch != scope.Branch || ns != scope.Namespace || runtime != "stub" || (status != "leased" && status != "running") || jobEpoch != epoch {
		return ErrDenied
	}
	return nil
}
func (p *PGStore) IssueGrant(ctx context.Context, epoch int64, scope Scope) (Grant, error) {
	if !scope.valid() {
		return Grant{}, ErrDenied
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return Grant{}, err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, "FOR SHARE")
	if err != nil {
		return Grant{}, err
	}
	if s.Stopped {
		return Grant{}, ErrStopped
	}
	if epoch != s.Epoch {
		return Grant{}, ErrEpoch
	}
	if err = checkJob(ctx, tx, scope, epoch); err != nil {
		return Grant{}, err
	}
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return Grant{}, err
	}
	g := Grant{ID: uuid.New(), Token: base64.RawURLEncoding.EncodeToString(raw), Epoch: epoch, Scope: scope}
	b, err := json.Marshal(scope)
	if err != nil {
		return Grant{}, err
	}
	// Use the database clock for both expiry and subsequent validation.
	err = tx.QueryRowContext(ctx, `INSERT INTO capability_grants(id,token_sha256,job_id,epoch,profile,scope,expires_at) VALUES($1,$2,$3,$4,$5,$6::jsonb,clock_timestamp()+$7*interval '1 second') RETURNING expires_at`, g.ID, tokenDigest(g.Token), scope.JobID, epoch, scope.Profile, string(b), scope.MaxDurationSeconds).Scan(&g.ExpiresAt)
	if err != nil {
		return Grant{}, err
	}
	if err = event(ctx, tx, epoch, "capability-broker", "grant_issued", map[string]any{"grant_id": g.ID, "scope": scope, "expires_at": g.ExpiresAt}); err != nil {
		return Grant{}, err
	}
	if err = tx.Commit(); err != nil {
		return Grant{}, err
	}
	return g, nil
}
func validateGrant(ctx context.Context, tx *sql.Tx, token string, scope Scope, lock string) (Grant, error) {
	if token == "" || !scope.valid() {
		return Grant{}, ErrDenied
	}
	s, err := readState(ctx, tx, "FOR SHARE")
	if err != nil {
		return Grant{}, err
	}
	if s.Stopped {
		return Grant{}, ErrStopped
	}
	var g Grant
	var stored []byte
	err = tx.QueryRowContext(ctx, `SELECT id,epoch,scope,expires_at FROM capability_grants WHERE token_sha256=$1 AND revoked_at IS NULL AND expires_at>clock_timestamp() `+lock, tokenDigest(token)).Scan(&g.ID, &g.Epoch, &stored, &g.ExpiresAt)
	if err == sql.ErrNoRows {
		return g, ErrDenied
	}
	if err != nil {
		return g, err
	}
	if err = json.Unmarshal(stored, &g.Scope); err != nil {
		return g, err
	}
	if g.Epoch != s.Epoch {
		return g, ErrEpoch
	}
	if g.Scope != scope {
		return g, ErrDenied
	}
	if err = checkJob(ctx, tx, scope, s.Epoch); err != nil {
		return g, err
	}
	// PostgreSQL now() is fixed at transaction start, and even a volatile WHERE
	// predicate may run before a row-lock wait. Recheck the actual database
	// clock only after every policy/grant/job lock is held.
	var unexpired bool
	if err = tx.QueryRowContext(ctx, `SELECT $1::timestamptz > clock_timestamp()`, g.ExpiresAt).Scan(&unexpired); err != nil {
		return g, err
	}
	if !unexpired {
		return g, ErrDenied
	}
	return g, nil
}
func (p *PGStore) CheckGrant(ctx context.Context, token string, scope Scope) error {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	g, err := validateGrant(ctx, tx, token, scope, "FOR SHARE")
	if err != nil {
		return err
	}
	if err = event(ctx, tx, g.Epoch, "capability-broker", "grant_used", map[string]any{"grant_id": g.ID, "job_id": scope.JobID, "tool": scope.Tool, "destination": scope.Destination}); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteGrant records only the bounded stub invocation outcome, never a merge
// or verification attestation. The same epoch/grant/scope checks and job update
// are atomic with respect to stop, expiry and concurrent completions.
func (p *PGStore) CompleteGrant(ctx context.Context, token string, scope Scope) error {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	g, err := validateGrant(ctx, tx, token, scope, "FOR UPDATE")
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET status='succeeded',result_code='completed',completed_at=now(),lease_owner=NULL,lease_expires_at=NULL WHERE id=$1 AND status IN ('leased','running') AND safety_epoch=$2`, scope.JobID, g.Epoch)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrDenied
	}
	if _, err = tx.ExecContext(ctx, `UPDATE capability_grants SET revoked_at=now() WHERE id=$1`, g.ID); err != nil {
		return err
	}
	if err = event(ctx, tx, g.Epoch, "capability-broker", "stub_completed", map[string]any{"grant_id": g.ID, "job_id": scope.JobID}); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeGrant revokes only broker-local tokens. These are opaque handles, never
// provider bearer credentials, so the next use deterministically fails closed.
func (p *PGStore) RevokeGrant(ctx context.Context, id uuid.UUID, actor string) error {
	if strings.TrimSpace(actor) == "" {
		return ErrDenied
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, "FOR SHARE")
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE capability_grants SET revoked_at=COALESCE(revoked_at,now()) WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrDenied
	}
	if err = event(ctx, tx, s.Epoch, actor, "grant_revoked", map[string]any{"grant_id": id}); err != nil {
		return err
	}
	return tx.Commit()
}
