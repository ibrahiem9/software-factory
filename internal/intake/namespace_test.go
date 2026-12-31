package intake

import (
	"context"
	"errors"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
)

func TestNamespaceCreatesScopedDispatchBindingAndRejectsDrift(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	namespaces := KubernetesNamespaces{Client: client}
	for i := 0; i < 2; i++ {
		if err := namespaces.Ensure(ctx, "factory-test", "test"); err != nil {
			t.Fatal(err)
		}
	}
	bindings, err := client.RbacV1().RoleBindings("factory-test").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings.Items) != 1 {
		t.Fatalf("bindings=%d", len(bindings.Items))
	}
	binding := bindings.Items[0]
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != "factory-dispatch-jobs" || len(binding.Subjects) != 1 || binding.Subjects[0].Name != "dispatcher" || binding.Subjects[0].Namespace != "agent-platform" {
		t.Fatalf("wrong scope: %+v", binding)
	}
	binding.Subjects[0].Name = "unapproved"
	if _, err = client.RbacV1().RoleBindings("factory-test").Update(ctx, &binding, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = namespaces.Ensure(ctx, "factory-test", "test"); err == nil {
		t.Fatal("accepted drifted dispatcher grant")
	}
}
func TestNamespaceRejectsWrongOwnerBeforeGrant(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "factory-test", Labels: map[string]string{projectKeyLabel: "other"}}})
	if err := (KubernetesNamespaces{Client: client}).Ensure(context.Background(), "factory-test", "test"); err == nil {
		t.Fatal("accepted namespace owned by another project")
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			t.Fatalf("unexpected create: %+v", action)
		}
	}
}
func TestNamespaceRechecksStopBetweenProviderCalls(t *testing.T) {
	gate := &testSafety{}
	ctx, err := safetycontext.Pin(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "namespaces", func(action kubetesting.Action) (bool, runtime.Object, error) { gate.epoch++; return false, nil, nil })
	if err = (KubernetesNamespaces{Client: client}).Ensure(ctx, "factory-test", "test"); !errors.Is(err, errSafetyTest) {
		t.Fatalf("ensure after epoch changed: %v", err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			t.Fatal("created namespace/grant after fleet stop")
		}
	}
}
