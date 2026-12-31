package intake

import (
	"context"
	"fmt"
	"reflect"

	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const projectKeyLabel = "software-factory.io/project-key"
const dispatchBindingName = "factory-dispatch-jobs"

type KubernetesNamespaces struct{ Client kubernetes.Interface }

func (k KubernetesNamespaces) Ensure(ctx context.Context, name, projectKey string) error {
	if err := safetycontext.Check(ctx); err != nil {
		return err
	}
	ns, err := k.Client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if err := safetycontext.Check(ctx); err != nil {
			return err
		}
		ns, err = k.Client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{projectKeyLabel: projectKey}}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return k.Ensure(ctx, name, projectKey)
		}
	}
	if err != nil {
		return err
	}
	if ns.Labels[projectKeyLabel] != projectKey || ns.DeletionTimestamp != nil {
		return fmt.Errorf("namespace %q is not owned by project %q", name, projectKey)
	}
	return k.ensureDispatchBinding(ctx, name, projectKey)
}

// The binding delegates only namespaced Job management to the dispatcher.
// Workers receive neither this identity nor a platform secret through intake.
func (k KubernetesNamespaces) ensureDispatchBinding(ctx context.Context, namespace, projectKey string) error {
	expected := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: dispatchBindingName, Namespace: namespace, Labels: map[string]string{projectKeyLabel: projectKey}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: dispatchBindingName},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "dispatcher", Namespace: "agent-platform"}}}
	if err := safetycontext.Check(ctx); err != nil {
		return err
	}
	existing, err := k.Client.RbacV1().RoleBindings(namespace).Get(ctx, dispatchBindingName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if err := safetycontext.Check(ctx); err != nil {
			return err
		}
		_, err = k.Client.RbacV1().RoleBindings(namespace).Create(ctx, expected, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return k.ensureDispatchBinding(ctx, namespace, projectKey)
		}
		return err
	}
	if err != nil {
		return err
	}
	if existing.DeletionTimestamp != nil || existing.Labels[projectKeyLabel] != projectKey || existing.RoleRef != expected.RoleRef || !reflect.DeepEqual(existing.Subjects, expected.Subjects) {
		return fmt.Errorf("namespace %q dispatcher binding differs from approved scope", namespace)
	}
	return nil
}
