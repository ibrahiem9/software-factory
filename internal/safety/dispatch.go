package safety

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DispatchIntent prevents cleanup confirmation while a Kubernetes create can
// still complete after a stop. An ambiguous create is never automatically
// resolved from an absent lookup: the request might still be in flight.
type DispatchIntent struct {
	ID        uuid.UUID `json:"id"`
	JobID     uuid.UUID `json:"job_id"`
	Epoch     int64     `json:"epoch"`
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

func (p *PGStore) pendingDispatch(ctx context.Context) ([]DispatchIntent, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT id,job_id,epoch,namespace,name,created_at FROM fleet_dispatch_intents WHERE resolved_at IS NULL ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []DispatchIntent{}
	for rows.Next() {
		var i DispatchIntent
		if err = rows.Scan(&i.ID, &i.JobID, &i.Epoch, &i.Namespace, &i.Name, &i.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, i)
	}
	return result, rows.Err()
}
func (p *PGStore) BeginDispatch(ctx context.Context, epoch int64, jobID uuid.UUID, ns, name string) (uuid.UUID, error) {
	if jobID == uuid.Nil || ns == "" || name != "worker-"+jobID.String() {
		return uuid.Nil, ErrDenied
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, "FOR SHARE")
	if err != nil {
		return uuid.Nil, err
	}
	if s.Stopped {
		return uuid.Nil, ErrStopped
	}
	if s.Epoch != epoch {
		return uuid.Nil, ErrEpoch
	}
	var matches bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j JOIN tasks t ON t.id=j.task_id JOIN projects p ON p.id=t.project_id WHERE j.id=$1 AND j.safety_epoch=$2 AND j.status='leased' AND p.namespace=$3)`, jobID, epoch, ns).Scan(&matches); err != nil {
		return uuid.Nil, err
	}
	if !matches {
		return uuid.Nil, ErrDenied
	}
	id := uuid.New()
	if _, err = tx.ExecContext(ctx, `INSERT INTO fleet_dispatch_intents(id,job_id,epoch,namespace,name) VALUES($1,$2,$3,$4,$5)`, id, jobID, epoch, ns, name); err != nil {
		return uuid.Nil, err
	}
	if err = event(ctx, tx, epoch, "dispatcher", "dispatch_started", map[string]any{"intent_id": id, "job_id": jobID, "namespace": ns, "name": name}); err != nil {
		return uuid.Nil, err
	}
	if err = tx.Commit(); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}
func (p *PGStore) EndDispatch(ctx context.Context, id uuid.UUID) error {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var epoch int64
	err = tx.QueryRowContext(ctx, `UPDATE fleet_dispatch_intents SET resolved_at=COALESCE(resolved_at,now()) WHERE id=$1 RETURNING epoch`, id).Scan(&epoch)
	if err != nil {
		return err
	}
	if err = event(ctx, tx, epoch, "dispatcher", "dispatch_returned", map[string]any{"intent_id": id}); err != nil {
		return err
	}
	return tx.Commit()
}

// ResolveDispatch records a trusted human's attestation that the exact remote
// request has ended. An absent object is insufficient evidence on its own. The
// HTTP controller additionally requires a clean observed fleet inventory.
func (p *PGStore) ResolveDispatch(ctx context.Context, id uuid.UUID, actor, reason string) error {
	if !validActorReason(actor, reason) {
		return ErrDenied
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s, err := readState(ctx, tx, "FOR UPDATE")
	if err != nil {
		return err
	}
	if !s.Stopped {
		return ErrRecovery
	}
	var epoch int64
	err = tx.QueryRowContext(ctx, `UPDATE fleet_dispatch_intents SET resolved_at=now() WHERE id=$1 AND resolved_at IS NULL AND created_at < now()-interval '30 seconds' RETURNING epoch`, id).Scan(&epoch)
	if err == sql.ErrNoRows {
		return ErrRecovery
	}
	if err != nil {
		return err
	}
	if err = event(ctx, tx, s.Epoch, actor, "dispatch_reconciled", map[string]any{"intent_id": id, "dispatch_epoch": epoch, "reason": strings.TrimSpace(reason), "request_terminated": true}); err != nil {
		return err
	}
	return tx.Commit()
}
