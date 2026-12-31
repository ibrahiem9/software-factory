package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PodTermination survives API deletion and controller restart. A missing Pod is
// never evidence that processes on its node have exited.
type PodTermination struct {
	UID       string `json:"uid"`
	Epoch     int64  `json:"epoch"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	NodeName  string `json:"node_name"`
}

type PodEvidenceStore interface {
	RecordPodInventory(context.Context, []corev1.Pod) error
}

// Require explicit current termination states for every possible container,
// including restartable init sidecars and ephemeral containers. Phase alone can
// be set to Failed by the control plane when a node is lost.
func containersTerminated(p corev1.Pod) bool {
	if activePod(p) || len(p.Spec.Containers) == 0 {
		return false
	}
	ended := func(names []string, statuses []corev1.ContainerStatus) bool {
		for _, name := range names {
			found := false
			for _, s := range statuses {
				if s.Name == name && s.State.Terminated != nil && s.State.Terminated.ContainerID != "" && !s.State.Terminated.FinishedAt.IsZero() {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	var regular, init, ephemeral []string
	for _, c := range p.Spec.Containers {
		regular = append(regular, c.Name)
	}
	for _, c := range p.Spec.InitContainers {
		init = append(init, c.Name)
	}
	for _, c := range p.Spec.EphemeralContainers {
		ephemeral = append(ephemeral, c.Name)
	}
	return ended(regular, p.Status.ContainerStatuses) && ended(init, p.Status.InitContainerStatuses) && ended(ephemeral, p.Status.EphemeralContainerStatuses)
}

// RecordPodInventory must commit before deleting any observed workload. It also
// records terminal container observations; disappearance never clears a row.
func (p *PGStore) RecordPodInventory(ctx context.Context, pods []corev1.Pod) error {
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
	for _, pod := range pods {
		if pod.UID == "" {
			return fmt.Errorf("%w: Pod %s/%s has no UID", ErrDenied, pod.Namespace, pod.Name)
		}
		conflict := "DO NOTHING"
		if !containersTerminated(pod) {
			conflict = "DO UPDATE SET epoch=EXCLUDED.epoch,node_name=CASE WHEN EXCLUDED.node_name<>'' THEN EXCLUDED.node_name ELSE fleet_pod_terminations.node_name END, resolved_at=NULL,resolved_by=NULL,evidence=NULL"
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO fleet_pod_terminations(pod_uid,epoch,namespace,name,node_name) VALUES($1,$2,$3,$4,$5) ON CONFLICT(pod_uid) `+conflict, string(pod.UID), s.Epoch, pod.Namespace, pod.Name, pod.Spec.NodeName)
		if err != nil {
			return err
		}
		if containersTerminated(pod) {
			type containerExit struct {
				Name        string      `json:"name"`
				ContainerID string      `json:"container_id"`
				FinishedAt  metav1.Time `json:"finished_at"`
				ExitCode    int32       `json:"exit_code"`
			}
			exits := []containerExit{}
			for _, statuses := range [][]corev1.ContainerStatus{pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses, pod.Status.EphemeralContainerStatuses} {
				for _, c := range statuses {
					if c.State.Terminated != nil {
						t := c.State.Terminated
						exits = append(exits, containerExit{c.Name, t.ContainerID, t.FinishedAt, t.ExitCode})
					}
				}
			}
			evidence, err := json.Marshal(exits)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE fleet_pod_terminations SET resolved_at=now(),resolved_by='fleet-controller',evidence=$2 WHERE pod_uid=$1 AND resolved_at IS NULL`, string(pod.UID), string(evidence))
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				if err = event(ctx, tx, s.Epoch, "fleet-controller", "pod_termination_observed", map[string]any{"pod": PodTermination{UID: string(pod.UID), Epoch: s.Epoch, Namespace: pod.Namespace, Name: pod.Name, NodeName: pod.Spec.NodeName}, "containers": exits}); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

func (p *PGStore) pendingPodTerminations(ctx context.Context) ([]PodTermination, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT pod_uid,epoch,namespace,name,node_name FROM fleet_pod_terminations WHERE resolved_at IS NULL ORDER BY pod_uid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := []PodTermination{}
	for rows.Next() {
		var pod PodTermination
		if err = rows.Scan(&pod.UID, &pod.Epoch, &pod.Namespace, &pod.Name, &pod.NodeName); err != nil {
			return nil, err
		}
		pending = append(pending, pod)
	}
	return pending, rows.Err()
}

func (p *PGStore) attestPodTermination(ctx context.Context, uid, actor, reason string) error {
	if uid == "" || !validActorReason(actor, reason) {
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
	var pod PodTermination
	err = tx.QueryRowContext(ctx, `UPDATE fleet_pod_terminations SET resolved_at=now(),resolved_by=$2,evidence=$3 WHERE pod_uid=$1 AND epoch=$4 AND resolved_at IS NULL RETURNING pod_uid,epoch,namespace,name,node_name`, uid, actor, reason, s.Epoch).Scan(&pod.UID, &pod.Epoch, &pod.Namespace, &pod.Name, &pod.NodeName)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: unresolved Pod UID required", ErrRecovery)
	}
	if err != nil {
		return err
	}
	if err = event(ctx, tx, s.Epoch, actor, "pod_termination_attested", map[string]any{"pod": pod, "reason": reason}); err != nil {
		return err
	}
	return tx.Commit()
}

// ResolvePodTermination accepts independent human evidence only after fresh
// cleanup reports no active resources. The separate recovery identity is wired
// by Handler; it does not resume work or resolve any dispatch create intent.
func (c *Controller) ResolvePodTermination(ctx context.Context, uid, actor, reason string) (State, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	lock, err := c.Store.lockCleanup(ctx)
	if err != nil {
		return State{}, err
	}
	defer lock.Rollback()
	s, err := c.Store.State(ctx)
	if err != nil {
		return s, err
	}
	if !s.Stopped || c.Jobs == nil {
		return s, ErrRecovery
	}
	jobs, err := c.Jobs.Terminate(ctx)
	if err != nil || len(jobs) != 0 {
		return s, ErrRecovery
	}
	if err = c.Store.attestPodTermination(ctx, uid, actor, reason); err != nil {
		return s, err
	}
	lock.Rollback()
	return c.Reconcile(ctx)
}
