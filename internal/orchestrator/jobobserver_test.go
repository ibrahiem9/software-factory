package orchestrator_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	orch "github.com/ibrahiem9/software-factory/internal/orchestrator"
)

func observedJob(namespace string, id uuid.UUID, conditions ...batchv1.JobCondition) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-" + id.String(), Namespace: namespace},
		Status:     batchv1.JobStatus{Conditions: conditions},
	}
}

func TestKubernetesJobObserver(t *testing.T) {
	active, complete, failed, missing := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	client := fake.NewSimpleClientset(
		observedJob("factory-test", active),
		observedJob("factory-test", complete, batchv1.JobCondition{
			Type: batchv1.JobComplete, Status: corev1.ConditionTrue,
		}),
		observedJob("factory-test", failed, batchv1.JobCondition{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		}),
	)
	observer := &orch.KubernetesJobObserver{Client: client}
	ctx := context.Background()
	for _, tc := range []struct {
		id   uuid.UUID
		want orch.ObservedJobState
	}{
		{active, orch.ObservedJobActive},
		{complete, orch.ObservedJobComplete},
		{failed, orch.ObservedJobFailed},
		{missing, orch.ObservedJobActive},
	} {
		got, err := observer.Observe(ctx, "factory-test", tc.id)
		if err != nil {
			t.Fatalf("Observe(%s): %v", tc.id, err)
		}
		if got != tc.want {
			t.Errorf("Observe(%s) = %q, want %q", tc.id, got, tc.want)
		}
	}

	client.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api unavailable")
	})
	if _, err := observer.Observe(ctx, "factory-test", active); err == nil {
		t.Fatal("Observe should surface API errors")
	}

	if _, err := (&orch.KubernetesJobObserver{}).Observe(ctx, "factory-test", active); err == nil {
		t.Fatal("Observe without a client should fail")
	}
}

func TestKubernetesJobObserverIgnoresInactiveConditions(t *testing.T) {
	id := uuid.New()
	client := fake.NewSimpleClientset(observedJob("factory-test", id,
		batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionFalse},
		batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionFalse},
	))
	got, err := (&orch.KubernetesJobObserver{Client: client}).Observe(context.Background(), "factory-test", id)
	if err != nil || got != orch.ObservedJobActive {
		t.Fatalf("Observe = (%q, %v), want active", got, err)
	}
}
