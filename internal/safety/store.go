// Package safety implements deterministic fleet stop and bounded capability
// policy. A missing policy row or unavailable policy store denies work.
package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrStopped  = errors.New("fleet is stopped")
	ErrEpoch    = errors.New("stale fleet epoch")
	ErrDenied   = errors.New("capability denied")
	ErrRecovery = errors.New("fleet cleanup is not confirmed")
)

type State struct {
	PendingPodTerminations []PodTermination `json:"pending_pod_terminations"`
	DispatchIntents        []DispatchIntent `json:"dispatch_intents"`
	Epoch                  int64            `json:"epoch"`
	Stopped                bool             `json:"stopped"`
	Status                 string           `json:"status"`
	Actor                  string           `json:"actor"`
	Reason                 string           `json:"reason"`
	UpdatedAt              time.Time        `json:"updated_at"`
	ActiveJobs             []JobRef         `json:"active_jobs"`
	ActiveGrants           []uuid.UUID      `json:"active_grants"`
	Failures               []string         `json:"failures"`
}

type PGStore struct{ DB *sql.DB }

type rowQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readState(ctx context.Context, q rowQuery, lock string) (State, error) {
	var s State
	err := q.QueryRowContext(ctx, `SELECT epoch,stopped,status,actor,reason,updated_at FROM fleet_safety WHERE singleton=true `+lock).Scan(&s.Epoch, &s.Stopped, &s.Status, &s.Actor, &s.Reason, &s.UpdatedAt)
	return s, err
}
func (p *PGStore) State(ctx context.Context) (State, error) {
	s, err := readState(ctx, p.DB, "")
	if err != nil {
		return s, err
	}
	s.DispatchIntents, err = p.pendingDispatch(ctx)
	if err != nil {
		return s, err
	}
	s.ActiveGrants, err = p.activeGrants(ctx)
	if err != nil {
		return s, err
	}
	s.PendingPodTerminations, err = p.pendingPodTerminations(ctx)
	return s, err
}
func (p *PGStore) CurrentEpoch(ctx context.Context) (int64, error) {
	s, err := readState(ctx, p.DB, "")
	if err != nil {
		return 0, err
	}
	if s.Stopped {
		return s.Epoch, ErrStopped
	}
	return s.Epoch, nil
}
func (p *PGStore) CheckEpoch(ctx context.Context, epoch int64) error {
	e, err := p.CurrentEpoch(ctx)
	if err != nil {
		return err
	}
	if e != epoch {
		return ErrEpoch
	}
	return nil
}
func event(ctx context.Context, tx *sql.Tx, epoch int64, actor, action string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fleet_safety_events(id,epoch,actor,action,payload) VALUES($1,$2,$3,$4,$5::jsonb)`, uuid.New(), epoch, actor, action, string(b))
	return err
}
func validActorReason(actor, reason string) bool {
	return strings.TrimSpace(actor) != "" && strings.TrimSpace(reason) != "" && len(reason) <= 4096
}

// quarantine prevents restart/recovery from dispatching pre-stop work. Recovery
// never requeues a Job; operators must explicitly create fresh work.
func quarantine(ctx context.Context, tx *sql.Tx) error {
	var affected []byte
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(jsonb_build_object('job_id',j.id,'task_id',t.id,'namespace',p.namespace,'name','worker-'||j.id::text)),'[]'::jsonb) FROM jobs j JOIN tasks t ON t.id=j.task_id JOIN projects p ON p.id=t.project_id WHERE j.status IN ('queued','leased','running')`).Scan(&affected)
	if err != nil {
		return err
	}
	if string(affected) != "[]" {
		s, err := readState(ctx, tx, "")
		if err != nil {
			return err
		}
		if err = event(ctx, tx, s.Epoch, "fleet-controller", "work_quarantined", json.RawMessage(affected)); err != nil {
			return err
		}
	}

	_, err = tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled',lease_owner=NULL,lease_expires_at=NULL,completed_at=COALESCE(completed_at,now()) WHERE status IN ('queued','leased','running')`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET status='cancelled',completed_at=COALESCE(completed_at,now()) WHERE status IN ('queued','in_progress','waiting_on_approval')`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE factory_plan_issues SET state='blocked',evidence='Fleet stopped; explicit new plan revision and approval required' WHERE state='scheduled'`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE factory_plans SET approved_digest=NULL,approved_by=NULL,approved_at=NULL`)
	return err
}

// Stop commits the stop epoch before any remote cleanup. Repeated calls while
// stopped do not increment it, but are individually audited.
func (p *PGStore) Stop(ctx context.Context, actor, reason string) (State, error) {
	if !validActorReason(actor, reason) {
		return State{}, fmt.Errorf("%w: actor and reason required", ErrDenied)
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, "FOR UPDATE")
	if err != nil {
		return s, err
	}
	action := "stop_repeated"
	if !s.Stopped {
		_, err = tx.ExecContext(ctx, `UPDATE fleet_safety SET epoch=epoch+1,stopped=true,status='stopping',actor=$1,reason=$2,updated_at=now() WHERE singleton=true`, actor, reason)
		if err != nil {
			return s, err
		}
		s.Epoch++
		action = "stop"
	}
	// Broker tokens are checked on every use, so durable revocation immediately
	// disables these grants. No external bearer tokens are issued by this broker.
	rows, err := tx.QueryContext(ctx, `UPDATE capability_grants SET revoked_at=now() WHERE revoked_at IS NULL RETURNING id`)
	if err != nil {
		return s, err
	}
	revoked := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return s, err
		}
		revoked = append(revoked, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return s, err
	}

	if err = event(ctx, tx, s.Epoch, actor, action, map[string]any{"reason": reason, "revoked_grants": revoked}); err != nil {
		return s, err
	}
	if err = tx.Commit(); err != nil {
		return s, err
	}
	return p.State(ctx)
}
func (p *PGStore) recordCleanup(ctx context.Context, epoch int64, jobs []JobRef, failures []string, affected []JobRef) (State, error) {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, "FOR UPDATE")
	if err != nil {
		return s, err
	}
	if !s.Stopped || s.Epoch != epoch {
		return s, ErrEpoch
	}
	var active int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM capability_grants WHERE revoked_at IS NULL AND expires_at>now()`).Scan(&active); err != nil {
		return s, err
	}
	var intents int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM fleet_dispatch_intents WHERE resolved_at IS NULL`).Scan(&intents); err != nil {
		return s, err
	}
	var pendingPods int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM fleet_pod_terminations WHERE resolved_at IS NULL`).Scan(&pendingPods); err != nil {
		return s, err
	}
	status := "stopping"
	if len(jobs) == 0 && len(failures) == 0 && active == 0 && intents == 0 && pendingPods == 0 {
		status = "stopped_confirmed"
	}
	if _, err = tx.ExecContext(ctx, `UPDATE fleet_safety SET status=$1,updated_at=now() WHERE singleton=true`, status); err != nil {
		return s, err
	}
	// Persist incomplete cleanup evidence too; never infer success from a timeout.
	if err = event(ctx, tx, epoch, "fleet-controller", "cleanup", map[string]any{"jobs": jobs, "failures": failures, "active_grants": active, "status": status, "affected_jobs": affected, "pending_dispatch_intents": intents, "pending_pod_terminations": pendingPods}); err != nil {
		return s, err
	}
	if err = tx.Commit(); err != nil {
		return s, err
	}
	s.Status = status
	s.DispatchIntents, err = p.pendingDispatch(ctx)
	if err != nil {
		return s, err
	}
	s.ActiveGrants, err = p.activeGrants(ctx)
	if err != nil {
		return s, err
	}
	s.PendingPodTerminations, err = p.pendingPodTerminations(ctx)
	if err != nil {
		return s, err
	}
	s.ActiveJobs = jobs
	s.Failures = failures
	return s, nil
}
func (p *PGStore) quarantineStopped(ctx context.Context, epoch int64) error {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88003)`); err != nil {
		return err
	}
	s, err := readState(ctx, tx, "FOR UPDATE")
	if err != nil {
		return err
	}
	if !s.Stopped || s.Epoch != epoch {
		return ErrEpoch
	}
	if err = quarantine(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (p *PGStore) resume(ctx context.Context, epoch int64, actor, reason string) (State, error) {
	if !validActorReason(actor, reason) {
		return State{}, ErrDenied
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88004)`); err != nil {
		return State{}, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88003)`); err != nil {
		return State{}, err
	}
	s, err := readState(ctx, tx, "FOR UPDATE")
	if err != nil {
		return s, err
	}
	if !s.Stopped || s.Epoch != epoch || s.Status != "stopped_confirmed" {
		return s, ErrRecovery
	}
	var pendingPods int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM fleet_pod_terminations WHERE resolved_at IS NULL`).Scan(&pendingPods); err != nil {
		return s, err
	}
	if pendingPods != 0 {
		return s, ErrRecovery
	}
	if err = quarantine(ctx, tx); err != nil {
		return s, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE fleet_safety SET epoch=epoch+1,stopped=false,status='running',actor=$1,reason=$2,updated_at=now() WHERE singleton=true`, actor, reason); err != nil {
		return s, err
	}
	if err = event(ctx, tx, epoch+1, actor, "resume", map[string]string{"reason": reason}); err != nil {
		return s, err
	}
	if err = tx.Commit(); err != nil {
		return s, err
	}
	return p.State(ctx)
}

func (p *PGStore) activeGrants(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT id FROM capability_grants WHERE revoked_at IS NULL AND expires_at>now() ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// lockCleanup fences destructive Kubernetes cleanup against human recovery.
// Stop itself never takes this lock and can persist during an API outage.
func (p *PGStore) lockCleanup(ctx context.Context) (*sql.Tx, error) {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88004)`); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}
