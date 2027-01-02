package orchestrator

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ObservedJobState is the read-only state of a dispatched Kubernetes Job.
// Active includes Jobs that are still running, missing, or not yet terminal.
type ObservedJobState string

const (
	ObservedJobActive   ObservedJobState = ""
	ObservedJobFailed   ObservedJobState = "failed"
	ObservedJobComplete ObservedJobState = "complete"
)

// JobObserver reports the observed Kubernetes state for a dispatched worker
// Job. It never mutates the cluster and is optional so unit tests and embedded
// callers remain compatible.
type JobObserver interface {
	Observe(ctx context.Context, namespace string, jobID uuid.UUID) (ObservedJobState, error)
}

// KubernetesJobObserver looks up the deterministic worker Job name used by the
// dispatcher. A missing Job is treated as active: the row may have been cleaned
// up by TTL, and lease expiry remains the fallback.
type KubernetesJobObserver struct {
	Client kubernetes.Interface
}

var _ JobObserver = (*KubernetesJobObserver)(nil)

func (o *KubernetesJobObserver) Observe(ctx context.Context, namespace string, jobID uuid.UUID) (ObservedJobState, error) {
	if o == nil || o.Client == nil {
		return ObservedJobActive, errors.New("orchestrator: Kubernetes Job observer unavailable")
	}
	job, err := o.Client.BatchV1().Jobs(namespace).Get(ctx, "worker-"+jobID.String(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ObservedJobActive, nil
	}
	if err != nil {
		return ObservedJobActive, fmt.Errorf("orchestrator: observe Job %s/worker-%s: %w", namespace, jobID, err)
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobFailed:
			return ObservedJobFailed, nil
		case batchv1.JobComplete:
			return ObservedJobComplete, nil
		}
	}
	return ObservedJobActive, nil
}
