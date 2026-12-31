package safety

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
)

func job(name, namespace, app, part string) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{UID: types.UID(namespace + "-" + name), Name: name, Namespace: namespace, Labels: map[string]string{"app.kubernetes.io/name": app, "app.kubernetes.io/part-of": part}}}
}
func pod(name, namespace, app, part string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(namespace + "-" + name), Name: name, Namespace: namespace, Labels: map[string]string{"app.kubernetes.io/name": app, "app.kubernetes.io/part-of": part}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
}
func TestKubernetesStopTerminatesWorkerVerifierAndOrphanPodsAcrossNamespaces(t *testing.T) {
	client := fake.NewSimpleClientset(
		job("worker-a", "factory-a", "worker", "software-factory"), job("verifier-b", "factory-b", "verifier", "software-factory"),
		pod("orphan", "factory-c", "worker", "software-factory"),
		job("other-worker", "other", "worker", "unrelated"), pod("other-pod", "other", "worker", "unrelated"),
		job("controller", "agent-platform", "orchestrator", "software-factory"),
	)
	pending, err := (KubernetesJobs{Client: client, Evidence: evidenceFunc(func(context.Context, []corev1.Pod) error { return nil })}).Terminate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("fake immediate deletion still pending: %+v", pending)
	}
	for _, ref := range []JobRef{{Name: "other-worker", Namespace: "other"}, {Name: "controller", Namespace: "agent-platform"}} {
		if _, err = client.BatchV1().Jobs(ref.Namespace).Get(context.Background(), ref.Name, metav1.GetOptions{}); err != nil {
			t.Fatalf("unrelated job deleted: %+v", ref)
		}
	}
	if _, err = client.CoreV1().Pods("other").Get(context.Background(), "other-pod", metav1.GetOptions{}); err != nil {
		t.Fatal("unrelated pod deleted")
	}
	for _, action := range client.Actions() {
		if d, ok := action.(kubetesting.DeleteAction); ok {
			if d.GetDeleteOptions().GracePeriodSeconds == nil || *d.GetDeleteOptions().GracePeriodSeconds != 0 {
				t.Fatal("stop used cooperative grace period")
			}
		}
	}
}
func TestKubernetesDeleteAcknowledgementIsNotTerminationEvidence(t *testing.T) {
	client := fake.NewSimpleClientset(job("worker-a", "factory-a", "worker", "software-factory"), pod("live", "factory-a", "worker", "software-factory"))
	client.PrependReactor("delete", "*", func(kubetesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
	pending, err := (KubernetesJobs{Client: client, Evidence: evidenceFunc(func(context.Context, []corev1.Pod) error { return nil })}).Terminate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("delete ACK incorrectly cleared inventory: %+v", pending)
	}
	kinds := map[string]bool{}
	for _, ref := range pending {
		kinds[ref.Kind] = true
	}
	if !kinds["Job"] || !kinds["Pod"] {
		t.Fatalf("missing resource observations: %+v", pending)
	}
}
func TestKubernetesCleanupFailuresRemainVisible(t *testing.T) {
	client := fake.NewSimpleClientset(job("worker-a", "factory-a", "worker", "software-factory"))
	client.PrependReactor("delete", "jobs", func(kubetesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("forbidden") })
	pending, err := (KubernetesJobs{Client: client, Evidence: evidenceFunc(func(context.Context, []corev1.Pod) error { return nil })}).Terminate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "forbidden") || len(pending) != 1 {
		t.Fatalf("failure erased: pending=%+v error=%v", pending, err)
	}
	client.PrependReactor("list", "jobs", func(kubetesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	if _, err = (KubernetesJobs{Client: client, Evidence: evidenceFunc(func(context.Context, []corev1.Pod) error { return nil })}).Terminate(context.Background()); err == nil {
		t.Fatal("unobservable fleet treated as empty")
	}
}

// A unit fixture; composition tests use the real Postgres evidence store.
type evidenceFunc func(context.Context, []corev1.Pod) error

func (f evidenceFunc) RecordPodInventory(ctx context.Context, pods []corev1.Pod) error {
	return f(ctx, pods)
}

func TestKubernetesEvidenceMustCommitBeforeAnyDeletion(t *testing.T) {
	for _, missing := range []bool{true, false} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			client := fake.NewSimpleClientset(job("worker", "factory", "worker", "software-factory"), pod("worker-pod", "factory", "worker", "software-factory"))
			k := KubernetesJobs{Client: client}
			if !missing {
				k.Evidence = evidenceFunc(func(context.Context, []corev1.Pod) error { return errors.New("database unavailable") })
			}
			if _, err := k.Terminate(context.Background()); err == nil {
				t.Fatal("cleanup allowed without durable evidence")
			}
			for _, action := range client.Actions() {
				if action.GetVerb() == "delete" {
					t.Fatal("deleted before evidence committed")
				}
			}
		})
	}
}

func TestKubernetesInventoriesPodsBeforeJobCascade(t *testing.T) {
	p := pod("child", "factory", "worker", "software-factory")
	client := fake.NewSimpleClientset(job("parent", "factory", "worker", "software-factory"), p)
	recorded := false
	evidence := evidenceFunc(func(_ context.Context, pods []corev1.Pod) error {
		for _, candidate := range pods {
			if candidate.UID == p.UID {
				recorded = true
			}
		}
		return nil
	})
	client.PrependReactor("delete", "jobs", func(kubetesting.Action) (bool, runtime.Object, error) {
		if !recorded {
			t.Error("Job deletion preceded Pod inventory commit")
		}
		// Simulate garbage collection removing the Pod before the next list.
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), p.Namespace, p.Name); err != nil {
			t.Error(err)
		}
		return false, nil, nil
	})
	if _, err := (KubernetesJobs{Client: client, Evidence: evidence}).Terminate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !recorded {
		t.Fatal("cascade erased unrecorded Pod")
	}
}
