#!/usr/bin/env bash
# bootstrap-platform.sh — install platform services into an existing k3d cluster.
#
# Phase A scope (so far — A6 + A7): Postgres + migrations + MinIO.
# Later: Gitea (A8), fake-Slack (A14), Loki+Fluent-Bit (A16),
# kube-prometheus-stack (A18). Each will add a step below.
#
# Sequencing (per local-setup-plan.md §"Bootstrap sequence" steps 9–10, 11, 16, 18, 21):
#   1. Apply base manifests (namespaces, RBAC).
#   2. Seed namespace-scoped k8s secrets from .env.local.
#   3. helm upgrade --install postgres (Bitnami).
#   4. Wait for the Postgres StatefulSet to be Ready.
#   5. Apply the migrate Job (A3) and wait for completion.
#   6. helm upgrade --install minio + wait for the Deployment Ready.
#   7. Bootstrap the MinIO bucket + prefixes (bootstrap-minio.sh).
#
# Idempotent end-to-end: re-running on a healthy cluster should produce
# `unchanged` / `Job already complete` and exit 0.
#
# Usage:
#   ./local/scripts/bootstrap-platform.sh
#
# Pre-reqs (enforced by check-prereqs.sh, called by cluster-up.sh — not re-run here):
#   - k3d cluster `agent-local` is up
#   - kubectl context points at it
#   - .env.local exists at the repo root and has POSTGRES_* values filled in

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"

if [[ ! -f "${ENV_FILE}" ]]; then
  echo "ERROR: ${ENV_FILE} not found. Copy local/.env.local.example and fill it in." >&2
  exit 1
fi

# Sanity check kubectl context — refuse to install platform Helm charts into
# a non-k3d cluster by accident.
CTX="$(kubectl config current-context 2>/dev/null || true)"
case "${CTX}" in
  k3d-agent-local) : ;;
  *)
    echo "ERROR: kubectl context is '${CTX}', expected 'k3d-agent-local'." >&2
    echo "       Run: ./local/scripts/cluster-up.sh" >&2
    exit 1
    ;;
esac

# --- 1. Base manifests (namespaces) --------------------------------------
echo
echo "== Applying base manifests (namespaces) =="
kubectl apply -k "${REPO_ROOT}/local/manifests/base/"

# --- 2. Seed secrets from .env.local -------------------------------------
echo
echo "== Seeding secrets =="
"${REPO_ROOT}/local/scripts/seed-secrets.sh" "${ENV_FILE}"

# --- 3. Install Postgres (Bitnami chart) ---------------------------------
# Pinned to chart 18.5.15 (Postgres 17.x app). Bump deliberately, mirror in
# local-setup-plan.md §"Bootstrap sequence" step 10.
echo
echo "== helm upgrade --install postgres =="
# --create-namespace is a belt-and-suspenders: step 1 already applies the base
# manifests that create agent-platform, but this keeps helm self-sufficient if
# the namespace is ever absent. No --wait here — the rollout status below is the
# single readiness gate (it surfaces which pod/condition is blocking).
helm upgrade --install postgres \
  oci://registry-1.docker.io/bitnamicharts/postgresql \
  --version 18.5.15 \
  --namespace agent-platform \
  --create-namespace \
  --values "${REPO_ROOT}/local/charts/values/postgres-values.yaml"

# --- 4. Wait for Postgres readiness --------------------------------------
# Bitnami chart deploys a StatefulSet named "<release>-postgresql".
echo
echo "== Waiting for Postgres pod readiness =="
kubectl -n agent-platform rollout status statefulset/postgres-postgresql --timeout=300s

# --- 5. Apply migrations (A3) --------------------------------------------
# The migrate Job has restartPolicy=Never + backoffLimit=3. A re-run after
# success will fail to create a new pod for an already-completed Job; we
# delete-then-apply to make this script re-runnable.
echo
echo "== Applying migrate Job =="
if kubectl -n agent-platform get job migrate >/dev/null 2>&1; then
  echo "  Deleting existing 'migrate' Job for a clean re-run."
  kubectl -n agent-platform delete job migrate --wait=true
fi

kubectl kustomize --load-restrictor LoadRestrictionsNone "${REPO_ROOT}/local/manifests/platform/" \
  | kubectl apply -f -

echo
echo "== Waiting for migrations to complete =="
kubectl -n agent-platform wait --for=condition=complete job/migrate --timeout=180s

# --- 6. Install MinIO (A7) -----------------------------------------------
# Pinned to chart 5.4.0. Standalone mode deploys a Deployment named "minio"
# (not a StatefulSet — unlike Postgres), so the readiness wait targets it.
echo
echo "== helm upgrade --install minio =="
helm repo add minio https://charts.min.io/ >/dev/null 2>&1 || true
helm repo update minio >/dev/null
helm upgrade --install minio minio/minio \
  --version 5.4.0 \
  --namespace agent-platform \
  --create-namespace \
  --values "${REPO_ROOT}/local/charts/values/minio-values.yaml"

echo
echo "== Waiting for MinIO pod readiness =="
if ! kubectl -n agent-platform rollout status deployment/minio --timeout=300s; then
  echo "ERROR: MinIO did not become ready; collecting rollout diagnostics." >&2
  kubectl -n agent-platform get deployment minio -o wide >&2 || true
  kubectl -n agent-platform get pods,pvc -o wide >&2 || true
  kubectl -n agent-platform describe deployment/minio >&2 || true
  kubectl -n agent-platform describe pods -l app=minio,release=minio >&2 || true
  kubectl -n agent-platform logs deployment/minio --all-containers=true --tail=100 >&2 || true
  kubectl -n agent-platform get events --sort-by=.lastTimestamp >&2 || true
  exit 1
fi

# --- 7. Bootstrap MinIO bucket + prefixes (A7) ---------------------------
echo
echo "== Bootstrapping MinIO bucket + prefixes =="
"${REPO_ROOT}/local/scripts/bootstrap-minio.sh"

# --- 8. Provision Gitea's role + database in the shared Postgres (A8) -----
# Gitea uses a dedicated `gitea` role/database in the A6 Postgres rather than a
# bundled instance. Created here (idempotently) before the chart starts, using
# the superuser creds. Passwords are passed as psql vars (:'pw') so reserved
# chars can't break the SQL.
echo
echo "== Provisioning Gitea role + database in Postgres =="
PG_POD=postgres-postgresql-0
SUPER_PASS="$(kubectl -n agent-platform get secret postgres-credentials -o jsonpath='{.data.postgres-password}' | base64 -d)"
GITEA_DB_PASS="$(kubectl -n agent-platform get secret gitea-postgres -o jsonpath='{.data.password}' | base64 -d)"
psql_super() {
  kubectl -n agent-platform exec -i "${PG_POD}" -- env PGPASSWORD="${SUPER_PASS}" psql -U postgres -v ON_ERROR_STOP=1 "$@"
}
# Assign the query result to a var (a standalone assignment, so `set -e` aborts
# if psql can't connect/authenticate) rather than piping into `grep -q`, whose
# exit code would mask a failed connection and make us CREATE against a broken
# session. An absent role/db is a successful query returning empty output.
gitea_role="$(psql_super -tAc "SELECT 1 FROM pg_roles WHERE rolname='gitea'")"
# NOTE: :'pw' interpolation only happens when psql reads SQL from stdin (or a
# file) — NOT from -c, which sends the string to the server verbatim. So the
# password-bearing statements are piped in, with -v pw=… still passed as args.
if [[ "${gitea_role}" != "1" ]]; then
  echo "CREATE ROLE gitea LOGIN PASSWORD :'pw'" | psql_super -v pw="${GITEA_DB_PASS}"
  echo "  created role gitea"
else
  # Keep the role password in sync with the secret on re-runs.
  echo "ALTER ROLE gitea LOGIN PASSWORD :'pw'" | psql_super -v pw="${GITEA_DB_PASS}"
  echo "  role gitea exists (password synced)"
fi
gitea_db="$(psql_super -tAc "SELECT 1 FROM pg_database WHERE datname='gitea'")"
if [[ "${gitea_db}" != "1" ]]; then
  psql_super -c "CREATE DATABASE gitea OWNER gitea"
  echo "  created database gitea"
else
  echo "  database gitea exists"
fi

# --- 9. Install Gitea (A8) -----------------------------------------------
# Pinned to chart 12.5.0 (appVersion 1.25.4). Standalone Deployment named
# "gitea". HA Postgres/Valkey subcharts disabled in the values file.
echo
echo "== helm upgrade --install gitea =="
helm repo add gitea-charts https://dl.gitea.com/charts/ >/dev/null 2>&1 || true
helm repo update gitea-charts >/dev/null
helm upgrade --install gitea gitea-charts/gitea \
  --version 12.5.0 \
  --namespace agent-platform \
  --create-namespace \
  --values "${REPO_ROOT}/local/charts/values/gitea-values.yaml"

echo
echo "== Waiting for Gitea pod readiness =="
kubectl -n agent-platform rollout status deployment/gitea --timeout=300s

# --- 10. Bootstrap Gitea org/repo/label (A8) -----------------------------
# Ensures the org/repo/agent-go label exist. Webhook fixture capture is gated
# inside bootstrap-gitea.sh — it only re-captures (and rebuilds the shim) when
# the fixture is missing or RECAPTURE_FIXTURE=1, so a routine bootstrap never
# overwrites the committed local/fixtures/gitea/issues-labeled.json.
echo
echo "== Bootstrapping Gitea (org/repo/label; fixture capture gated) =="
"${REPO_ROOT}/local/scripts/bootstrap-gitea.sh"

echo
echo "Platform bootstrap complete."
echo "  Postgres:   svc/postgres-postgresql.agent-platform:5432"
echo "  Schema:     applied via Job/migrate (10 tables — see local/migrations/)"
echo "  MinIO:      svc/minio.agent-platform:9000 (console :9001) — bucket agent-harness-local"
echo "  Gitea:      svc/gitea-http.agent-platform:3000 — org agent-org/demo-repo"
echo "  Next step:  A9 (claudestream parser), A13 (orchestrator/dispatcher)"
