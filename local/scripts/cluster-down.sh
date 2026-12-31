#!/usr/bin/env bash
# cluster-down.sh — tear down the local-mode k3d cluster.
#
# Removes the cluster and the local registry. Verifies no orphan Docker
# volumes are left behind (these would silently accumulate disk over time).

set -euo pipefail

CLUSTER_NAME="agent-local"
REGISTRY_NAME="agent-local-registry"

# --- Tear down the cluster (idempotent: --no-error makes missing cluster a warning, not a fail).
if k3d cluster list -o json 2>/dev/null | grep -q "\"name\":[[:space:]]*\"${CLUSTER_NAME}\""; then
  echo "Deleting k3d cluster '${CLUSTER_NAME}'..."
  k3d cluster delete "${CLUSTER_NAME}"
else
  echo "Cluster '${CLUSTER_NAME}' does not exist. Nothing to delete."
fi

# --- Tear down the local registry (k3d sometimes leaves it; explicit cleanup).
if k3d registry list -o json 2>/dev/null | grep -q "\"name\":[[:space:]]*\"k3d-${REGISTRY_NAME}\""; then
  echo "Deleting k3d registry 'k3d-${REGISTRY_NAME}'..."
  k3d registry delete "${REGISTRY_NAME}"
fi

# --- Orphan volume check. k3d names its volumes with a 'k3d-<cluster>-' prefix.
ORPHANS="$(docker volume ls -q --filter "name=k3d-${CLUSTER_NAME}-" 2>/dev/null || true)"
if [[ -n "${ORPHANS}" ]]; then
  echo
  echo "WARNING: orphan k3d volumes still present:" >&2
  echo "${ORPHANS}" >&2
  echo "Remove with: docker volume rm \$(docker volume ls -q --filter name=k3d-${CLUSTER_NAME}-)" >&2
  exit 1
fi

echo
echo "Teardown complete. No orphan volumes."
