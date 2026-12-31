package safety

import (
	"context"
	"errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubernetesJobs operates only on fleet worker/verifier labels, across every
// namespace. Platform controllers and unrelated workloads are not selected.
type KubernetesJobs struct {
	Client   kubernetes.Interface
	Evidence PodEvidenceStore
}

const fleetSelector = "app.kubernetes.io/part-of=software-factory,app.kubernetes.io/name in (worker,verifier)"

func activeJob(j batchv1.Job) bool {
	for _, c := range j.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return false
		}
	}
	return j.Status.CompletionTime == nil
}
func activePod(p corev1.Pod) bool {
	return p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
}
func (k KubernetesJobs) Terminate(ctx context.Context) ([]JobRef, error) {
	pending, _, err := k.TerminateWithEvidence(ctx)
	return pending, err
}
func (k KubernetesJobs) TerminateWithEvidence(ctx context.Context) ([]JobRef, []JobRef, error) {
	affected := []JobRef{}

	if k.Evidence == nil {
		return nil, nil, errors.New("durable Pod termination evidence unavailable")
	}
	if k.Client == nil {
		return nil, nil, errors.New("Kubernetes client unavailable")
	}
	opts := metav1.ListOptions{LabelSelector: fleetSelector}
	jobs, err := k.Client.BatchV1().Jobs("").List(ctx, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("list fleet Jobs: %w", err)
	}
	// Inventory must be committed before Job deletion can remove dependent Pods.
	pods, err := k.Client.CoreV1().Pods("").List(ctx, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("inventory fleet Pods: %w", err)
	}
	if err = k.Evidence.RecordPodInventory(ctx, pods.Items); err != nil {
		return nil, nil, fmt.Errorf("persist Pod termination inventory: %w", err)
	}
	var failures []error
	zero := int64(0)
	foreground := metav1.DeletePropagationForeground
	for _, j := range jobs.Items {
		if !activeJob(j) {
			continue
		}
		affected = append(affected, JobRef{Namespace: j.Namespace, Name: j.Name, Kind: "Job"})
		del := metav1.DeleteOptions{GracePeriodSeconds: &zero, PropagationPolicy: &foreground}
		if j.UID != "" {
			del.Preconditions = &metav1.Preconditions{UID: &j.UID}
		}
		if err = k.Client.BatchV1().Jobs(j.Namespace).Delete(ctx, j.Name, del); err != nil && !apierrors.IsNotFound(err) {
			failures = append(failures, fmt.Errorf("delete Job %s/%s: %w", j.Namespace, j.Name, err))
		}
	}
	// Deleting a Job may leave terminating/orphan Pods. Request immediate Pod
	// termination too, then observe both resource kinds in a fresh API read.
	pods, err = k.Client.CoreV1().Pods("").List(ctx, opts)
	if err != nil {
		failures = append(failures, fmt.Errorf("list fleet Pods: %w", err))
	} else if err = k.Evidence.RecordPodInventory(ctx, pods.Items); err != nil {
		failures = append(failures, fmt.Errorf("persist fresh Pod inventory: %w", err))
	} else {
		for _, p := range pods.Items {
			if !activePod(p) {
				continue
			}
			affected = append(affected, JobRef{Namespace: p.Namespace, Name: p.Name, Kind: "Pod"})
			del := metav1.DeleteOptions{GracePeriodSeconds: &zero}
			if p.UID != "" {
				del.Preconditions = &metav1.Preconditions{UID: &p.UID}
			}
			if err = k.Client.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, del); err != nil && !apierrors.IsNotFound(err) {
				failures = append(failures, fmt.Errorf("delete Pod %s/%s: %w", p.Namespace, p.Name, err))
			}
		}
	}
	pending := []JobRef{}
	remaining, err := k.Client.BatchV1().Jobs("").List(ctx, opts)
	if err != nil {
		failures = append(failures, fmt.Errorf("observe fleet Jobs: %w", err))
	} else {
		for _, j := range remaining.Items {
			if activeJob(j) {
				pending = append(pending, JobRef{Namespace: j.Namespace, Name: j.Name, Kind: "Job"})
			}
		}
	}
	remainingPods, err := k.Client.CoreV1().Pods("").List(ctx, opts)
	if err != nil {
		failures = append(failures, fmt.Errorf("observe fleet Pods: %w", err))
	} else if err = k.Evidence.RecordPodInventory(ctx, remainingPods.Items); err != nil {
		failures = append(failures, fmt.Errorf("persist final Pod inventory: %w", err))
	} else {
		for _, p := range remainingPods.Items {
			if activePod(p) {
				pending = append(pending, JobRef{Namespace: p.Namespace, Name: p.Name, Kind: "Pod"})
			}
		}
	}
	return pending, affected, errors.Join(failures...)
}
