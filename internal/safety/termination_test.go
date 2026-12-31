package safety

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func terminalPod() corev1.Pod {
	p := *pod("worker", "factory", "worker", "software-factory")
	p.Spec.NodeName = "node-a"
	p.Spec.Containers = []corev1.Container{{Name: "worker"}}
	p.Status.Phase = corev1.PodSucceeded
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "worker", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ContainerID: "containerd://exact-container", FinishedAt: metav1.NewTime(time.Now())}}}}
	return p
}

func TestTerminalEvidenceIncludesEveryContainer(t *testing.T) {
	for _, kind := range []string{"regular", "init-sidecar", "ephemeral"} {
		t.Run(kind, func(t *testing.T) {
			p := terminalPod()
			if !containersTerminated(p) {
				t.Fatal("complete terminal evidence rejected")
			}
			switch kind {
			case "regular":
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "extra"})
			case "init-sidecar":
				p.Spec.InitContainers = []corev1.Container{{Name: "extra"}}
			case "ephemeral":
				p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "extra"}}}
			}
			if containersTerminated(p) {
				t.Fatal("missing container termination accepted")
			}
		})
	}
	p := terminalPod()
	p.Status.Phase = corev1.PodFailed
	p.Status.ContainerStatuses = nil
	if containersTerminated(p) {
		t.Fatal("lost-node Failed phase alone accepted")
	}
	p = terminalPod()
	p.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.Time{}
	if containersTerminated(p) {
		t.Fatal("missing exit timestamp accepted")
	}
}

func TestPodEvidencePersistsUIDsAndCannotTrustReplacementOrPhase(t *testing.T) {
	db := database(t)
	ctx := context.Background()
	store := &PGStore{DB: db}
	_, err := store.Stop(ctx, "operator", "stop for test")
	requireNoError(t, err)
	p := terminalPod()
	p.Status.Phase = corev1.PodRunning
	requireNoError(t, store.RecordPodInventory(ctx, []corev1.Pod{p}))
	// Reconstruct the store, and observe an identically named replacement with a
	// different UID and complete terminal evidence. It cannot clear the old UID.
	restarted := &PGStore{DB: db}
	replacement := terminalPod()
	replacement.UID = "replacement-uid"
	requireNoError(t, restarted.RecordPodInventory(ctx, []corev1.Pod{replacement}))
	pending, err := restarted.pendingPodTerminations(ctx)
	requireNoError(t, err)
	if len(pending) != 1 || pending[0].UID != string(p.UID) || pending[0].NodeName != "node-a" {
		t.Fatalf("lost exact identity: %+v", pending)
	}
	p.Status.Phase = corev1.PodFailed
	p.Status.ContainerStatuses = nil
	requireNoError(t, restarted.RecordPodInventory(ctx, []corev1.Pod{p}))
	c := &Controller{Store: restarted, Jobs: cleanJobs()}
	state, err := c.Reconcile(ctx)
	requireNoError(t, err)
	if state.Status != "stopping" {
		t.Fatal("phase alone cleared termination obligation")
	}
	if _, err = c.Resume(ctx, "human", "try"); !errors.Is(err, ErrRecovery) {
		t.Fatalf("resume=%v", err)
	}
	// A stale confirmation is insufficient even at the transactional resume gate.
	_, err = db.Exec(`UPDATE fleet_safety SET status='stopped_confirmed'`)
	requireNoError(t, err)
	if _, err = restarted.resume(ctx, state.Epoch, "human", "stale confirmation"); !errors.Is(err, ErrRecovery) {
		t.Fatalf("stale status bypassed ledger: %v", err)
	}
	p = terminalPod()
	requireNoError(t, restarted.RecordPodInventory(ctx, []corev1.Pod{p}))
	state, err = c.Reconcile(ctx)
	requireNoError(t, err)
	if state.Status != "stopped_confirmed" || len(state.PendingPodTerminations) != 0 {
		t.Fatalf("terminal observation not accepted: %+v", state)
	}
	var observations int
	requireNoError(t, db.QueryRow(`SELECT count(*) FROM fleet_safety_events WHERE action='pod_termination_observed'`).Scan(&observations))
	if observations != 2 {
		t.Fatalf("missing terminal audit: %d", observations)
	}
	// Reappearance with live/incomplete status invalidates earlier resolution.
	p.Status.Phase = corev1.PodRunning
	requireNoError(t, restarted.RecordPodInventory(ctx, []corev1.Pod{p}))
	state, err = c.Reconcile(ctx)
	requireNoError(t, err)
	if state.Status != "stopping" || len(state.PendingPodTerminations) != 1 {
		t.Fatal("live reappearance kept old evidence")
	}
}

func TestPodEvidenceMissingUIDRollsBackWholeInventory(t *testing.T) {
	db := database(t)
	store := &PGStore{DB: db}
	ctx := context.Background()
	_, err := store.Stop(ctx, "operator", "test")
	requireNoError(t, err)
	good := terminalPod()
	bad := terminalPod()
	bad.UID = ""
	if err = store.RecordPodInventory(ctx, []corev1.Pod{good, bad}); !errors.Is(err, ErrDenied) {
		t.Fatalf("missing UID=%v", err)
	}
	var count int
	requireNoError(t, db.QueryRow(`SELECT count(*) FROM fleet_pod_terminations`).Scan(&count))
	if count != 0 {
		t.Fatal("partial inventory committed")
	}
}
