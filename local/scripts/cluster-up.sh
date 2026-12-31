#!/usr/bin/env bash
# cluster-up.sh — create the k3d cluster for local-mode bring-up.
#
# Reads RUNTIME_AUTH from .env.local (or env). Default: apikey.
#   apikey      → base k3d config only, no bind-mounts, no UID persistence.
#   host-mount  → adds ${HOME}/.claude (+ optionally ${HOME}/.codex) as
#                 bind-mount volumes, resolves $(id -u) into
#                 WORKER_RUN_AS_UID and persists to .env.local.
#
# Runs check-prereqs.sh first to fail fast on missing tools / bad mode.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"
CONFIG_FILE="${REPO_ROOT}/local/k3d/agent-local.yaml"

# --- Preflight.
"${REPO_ROOT}/local/scripts/check-prereqs.sh"

# Re-load .env.local after check-prereqs (it sources it too, but we run it
# in a subshell — re-source here so our own logic sees the same view).
if [[ -f "${ENV_FILE}" ]]; then
  # shellcheck disable=SC1090
  set -a; source "${ENV_FILE}"; set +a
fi

RUNTIME_AUTH="${RUNTIME_AUTH:-apikey}"
CLUSTER_NAME="agent-local"

# --- Skip if cluster is already up. Idempotent restart.
if k3d cluster list -o json 2>/dev/null | grep -q "\"name\":[[:space:]]*\"${CLUSTER_NAME}\""; then
  echo "Cluster '${CLUSTER_NAME}' already exists. Run cluster-down.sh first if you want a clean rebuild."
  exit 0
fi

# --- Build the k3d cluster create command.
declare -a EXTRA_ARGS=()

case "${RUNTIME_AUTH}" in
  apikey)
    echo "Mode: apikey (default). No host bind-mounts, no UID persistence."
    ;;

  host-mount)
    echo "Mode: host-mount (fallback). Adding ${HOST_CLAUDE_DIR} bind-mount."
    EXTRA_ARGS+=("--volume" "${HOST_CLAUDE_DIR}:/host-claude@server:*")

    # Codex is optional — only mount if the dir exists. The worker
    # init container is the one that decides whether to copy from it.
    if [[ -n "${HOST_CODEX_DIR:-}" && -d "${HOST_CODEX_DIR}" ]]; then
      echo "Also mounting ${HOST_CODEX_DIR} (full-profile Codex support)."
      EXTRA_ARGS+=("--volume" "${HOST_CODEX_DIR}:/host-codex@server:*")
    fi

    # Persist WORKER_RUN_AS_UID for the worker pod's init container.
    UID_NOW="$(id -u)"
    if grep -q '^WORKER_RUN_AS_UID=' "${ENV_FILE}" 2>/dev/null; then
      EXISTING="$(grep '^WORKER_RUN_AS_UID=' "${ENV_FILE}" | cut -d= -f2)"
      if [[ "${EXISTING}" != "${UID_NOW}" ]]; then
        echo "WARNING: ${ENV_FILE} has WORKER_RUN_AS_UID=${EXISTING} but \$(id -u)=${UID_NOW}."
        echo "         Leaving the existing value untouched. Edit by hand if you want it updated."
      else
        echo "WORKER_RUN_AS_UID=${UID_NOW} already in ${ENV_FILE}."
      fi
    else
      echo "Persisting WORKER_RUN_AS_UID=${UID_NOW} to ${ENV_FILE}."
      mkdir -p "$(dirname "${ENV_FILE}")"
      printf 'WORKER_RUN_AS_UID=%s\n' "${UID_NOW}" >> "${ENV_FILE}"
    fi
    ;;

  *)
    echo "ERROR: RUNTIME_AUTH=${RUNTIME_AUTH} is not recognized." >&2
    exit 1
    ;;
esac

# --- Create the cluster.
echo
echo "Creating k3d cluster '${CLUSTER_NAME}' from ${CONFIG_FILE}..."
# Bash 3.2 (macOS) treats an empty array as unset under nounset.
# The conditional expansion preserves separate arguments when mounts exist.
k3d cluster create --config "${CONFIG_FILE}" --wait ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"}

echo
echo "Cluster up. kubectl context: $(kubectl config current-context)"
echo "Next: deploy platform services (A6: Postgres, A7: MinIO, A8: Gitea)."
