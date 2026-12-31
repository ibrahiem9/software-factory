package dispatcher

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// JobCreator applies a rendered worker Job to the cluster. It is interface-
// shaped so the dispatcher loop unit-tests against client-go's fake clientset
// and runs against the real API in-cluster.
type JobCreator interface {
	Create(ctx context.Context, job *batchv1.Job) error
}

// ClientsetJobCreator is the client-go implementation.
type ClientsetJobCreator struct {
	Client kubernetes.Interface
}

var _ JobCreator = (*ClientsetJobCreator)(nil)

// Create applies the Job in its own namespace. An AlreadyExists error is
// treated as success: the Job name is deterministic (worker-${JOB_ID}), so a
// retried create after a partial failure is idempotent.
func (c *ClientsetJobCreator) Create(ctx context.Context, job *batchv1.Job) error {
	_, err := c.Client.BatchV1().Jobs(job.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("dispatcher: create Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	return nil
}

// NewInClusterCreator builds a JobCreator from the pod's in-cluster service
// account (the dispatcher Deployment binds an RBAC Role granting Jobs create in
// the project namespaces).
func NewInClusterCreator() (*ClientsetJobCreator, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("dispatcher: in-cluster config: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: build clientset: %w", err)
	}
	return &ClientsetJobCreator{Client: cs}, nil
}
