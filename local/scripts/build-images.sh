#!/usr/bin/env bash
# build-images.sh — build the harness container images and import them into the
# k3d cluster (objective A15). No registry: k3d imports the local Docker images
# straight into the node (mirrors bootstrap-gitea.sh's capture-shim import).
#
# Builds: orchestrator, dispatcher, worker (bundles claude-stub + run fixtures),
# fake-slack. The worker image is the dispatcher's WORKER_IMAGE for smoke.
#
# Idempotent + cache-friendly: Docker layer cache makes re-runs fast; the
# `k3d image import` is a no-op-ish copy each time.
#
# Usage: ./local/scripts/build-images.sh [cluster-name]   (default: agent-local)

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER_NAME="${1:-agent-local}"
TAG="local"

# image:tag  Dockerfile-path  (build context is always the repo root)
images=(
  "orchestrator:cmd/orchestrator/Dockerfile"
  "dispatcher:cmd/dispatcher/Dockerfile"
  "worker:cmd/worker/Dockerfile"
  "fake-slack:local/fake-slack/Dockerfile"
)

# LOCAL_PROFILE=full additionally builds the real-Claude worker image (Node +
# claude CLI + Go toolchain). Smoke never builds it — it's large and the stub
# image is all smoke needs. deploy.sh points the dispatcher's WORKER_IMAGE at
# worker-full:local in the full profile.
if [[ "${LOCAL_PROFILE:-smoke}" == "full" ]]; then
  echo "== LOCAL_PROFILE=full: also building worker-full (real Claude CLI) =="
  images+=("worker-full:cmd/worker/Dockerfile.full")

  # WORKER_PY=1 additionally builds the Python worker image (B8c) — the
  # per-project image a Python repo's projects.worker_image points at
  # (worker-full-py:local). Opt-in so a Go-only `make full` doesn't pay for it.
  if [[ "${WORKER_PY:-0}" == "1" ]]; then
    echo "== WORKER_PY=1: also building worker-full-py (Python + pytest) =="
    images+=("worker-full-py:cmd/worker/Dockerfile.full.py")
  fi
fi

cd "${REPO_ROOT}"

built=()
for entry in "${images[@]}"; do
  name="${entry%%:*}"
  dockerfile="${entry#*:}"
  echo "== docker build ${name}:${TAG} (${dockerfile}) =="
  docker build -f "${dockerfile}" -t "${name}:${TAG}" .
  built+=("${name}:${TAG}")
done

echo "== k3d image import → cluster '${CLUSTER_NAME}' =="
# One import call carries all images (faster than one tarball each).
k3d image import "${built[@]}" -c "${CLUSTER_NAME}"

echo "Done. Imported: ${built[*]}"
