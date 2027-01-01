package main

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ibrahiem9/software-factory/internal/blobstore"
)

// runArtifactKey returns the BlobStore key for a task's run artifact. A
// project worker receives POD_NAMESPACE through the Kubernetes Downward API so
// its key is scoped under that namespace and a shared bucket can enforce
// project-scoped IAM policies. Jobs without POD_NAMESPACE keep the legacy
// project-agnostic layout for backward compatibility.
func runArtifactKey(taskID uuid.UUID, namespace string) (string, error) {
	if namespace == "" {
		return blobstore.PrefixArtifacts + taskID.String() + "/run.json", nil
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return "", fmt.Errorf("worker: invalid POD_NAMESPACE %q: %s", namespace, strings.Join(errs, "; "))
	}
	return blobstore.PrefixArtifacts + namespace + "/" + taskID.String() + "/run.json", nil
}
