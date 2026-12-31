#!/usr/bin/env bash
# bootstrap-minio.sh — create the artifact bucket and prod-shaped key prefixes.
#
# Runs `mc` INSIDE the cluster as a one-shot Job (the operator host has no `mc`,
# and check-prereqs.sh does not require one). The Job reads root creds from the
# `minio-credentials` secret, so they never touch the host shell or argv.
#
# Idempotent: `mc mb --ignore-existing` is a no-op if the bucket exists, and the
# `.keep` prefix placeholders are overwritten harmlessly. The Job itself is
# delete-then-applied so re-runs don't collide with a completed Job (same
# pattern as the migrate Job in bootstrap-platform.sh).
#
# Usage:
#   ./local/scripts/bootstrap-minio.sh
#
# Pre-reqs:
#   - MinIO Helm release `minio` is installed and Ready in agent-platform
#     (bootstrap-platform.sh does this before calling here).
#   - `minio-credentials` secret exists (seed-secrets.sh).

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# Source .env.local for S3_BUCKET so the bucket we create matches the one the
# BlobStore client targets. bootstrap-platform.sh does NOT export it into our
# environment (it delegates env-sourcing to seed-secrets.sh in a separate
# process), and this script is also runnable standalone — so we read it here,
# mirroring seed-secrets.sh. Missing file → fall back to the default below.
if [[ -f "${REPO_ROOT}/.env.local" ]]; then
  set -a
  # shellcheck disable=SC1091
  source "${REPO_ROOT}/.env.local"
  set +a
fi

# Bucket name must match S3_BUCKET in .env.local / the BlobStore config seam.
BUCKET="${S3_BUCKET:-agent-harness-local}"

# Prefixes MUST stay in sync with internal/blobstore.Prefixes (Go side). A
# `.keep` placeholder per prefix makes them visible in the console before any
# real object lands.
PREFIXES=(transcripts artifacts checkpoints replan)

# The pinned MinIO-compatible image bundles the `mc` compatibility client. It
# replaces upstream minio/mc, whose public image is no longer pullable.
MC_IMAGE="docker.io/pgsty/minio:RELEASE.2026-08-04T00-00-00Z"

NS=agent-platform
ENDPOINT="http://minio.${NS}.svc.cluster.local:9000"

# Sanity check kubectl context — refuse to touch a non-k3d cluster.
CTX="$(kubectl config current-context 2>/dev/null || true)"
if [[ "${CTX}" != "k3d-agent-local" ]]; then
  echo "ERROR: kubectl context is '${CTX}', expected 'k3d-agent-local'." >&2
  echo "       Run: ./local/scripts/cluster-up.sh" >&2
  exit 1
fi

if ! kubectl -n "${NS}" get secret minio-credentials >/dev/null 2>&1; then
  echo "ERROR: secret minio-credentials not found in ${NS}." >&2
  echo "       Run: ./local/scripts/seed-secrets.sh" >&2
  exit 1
fi

# Space-separated prefix list for the in-pod `for` loop below. Expanded at
# script-render time; the loop body itself runs inside the Job container.
PREFIX_LIST="${PREFIXES[*]}"

echo "== Bootstrapping MinIO bucket '${BUCKET}' + prefixes =="

# Delete any prior completed Job so apply creates a fresh one.
if kubectl -n "${NS}" get job minio-bootstrap >/dev/null 2>&1; then
  echo "  Deleting existing 'minio-bootstrap' Job for a clean re-run."
  kubectl -n "${NS}" delete job minio-bootstrap --wait=true
fi

kubectl apply -f - <<YAML
apiVersion: batch/v1
kind: Job
metadata:
  name: minio-bootstrap
  namespace: ${NS}
  labels:
    app.kubernetes.io/name: minio-bootstrap
    app.kubernetes.io/component: blobstore
spec:
  backoffLimit: 3
  ttlSecondsAfterFinished: 120
  template:
    metadata:
      labels:
        app.kubernetes.io/name: minio-bootstrap
        app.kubernetes.io/component: blobstore
    spec:
      restartPolicy: Never
      containers:
        - name: mc
          image: ${MC_IMAGE}
          imagePullPolicy: IfNotPresent
          command: ["sh", "-c"]
          args:
            - |
              set -e
              mc alias set t "${ENDPOINT}" "\$MINIO_ROOT_USER" "\$MINIO_ROOT_PASSWORD"
              mc mb --ignore-existing "t/${BUCKET}"
              for p in ${PREFIX_LIST}; do
                echo -n '' | mc pipe "t/${BUCKET}/\$p/.keep"
              done
              echo "Bucket + prefixes ready:"
              mc ls -r "t/${BUCKET}/"
          env:
            - name: MINIO_ROOT_USER
              valueFrom:
                secretKeyRef:
                  name: minio-credentials
                  key: rootUser
            - name: MINIO_ROOT_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: minio-credentials
                  key: rootPassword
YAML

echo "== Waiting for minio-bootstrap Job to complete =="
kubectl -n "${NS}" wait --for=condition=complete job/minio-bootstrap --timeout=120s
kubectl -n "${NS}" logs job/minio-bootstrap

echo
echo "MinIO bootstrap complete. Bucket '${BUCKET}' with prefixes: ${PREFIXES[*]}"
