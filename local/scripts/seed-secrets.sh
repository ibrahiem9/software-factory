#!/usr/bin/env bash
# seed-secrets.sh — read .env.local and create k8s secrets per namespace.
#
# Idempotent: each secret is built with `kubectl create secret --dry-run=client
# -o yaml | kubectl apply -f -`. Re-running with unchanged inputs is a no-op
# (kubectl apply will report `unchanged`). Re-running with changed inputs
# updates in place.
#
# Seeded today:
#   - postgres-credentials  (ns agent-platform)  [A6]
#       postgres-password = $POSTGRES_SUPERUSER_PASSWORD
#       password          = $POSTGRES_PASSWORD
#   - postgres-dsn          (ns agent-platform)  [A6]
#       DATABASE_URL = postgres://$POSTGRES_USER:$POSTGRES_PASSWORD@postgres-postgresql.agent-platform.svc.cluster.local:5432/$POSTGRES_DB?sslmode=disable
#   - minio-credentials     (ns agent-platform)  [A7]
#       rootUser     = $MINIO_ROOT_USER
#       rootPassword = $MINIO_ROOT_PASSWORD
#   - gitea-admin-credentials (ns agent-platform)  [A8]
#       username = $GITEA_ADMIN_USER
#       password = $GITEA_ADMIN_PASSWORD
#   - gitea-postgres        (ns agent-platform)  [A8]
#       password = $GITEA_DB_PASSWORD   (Gitea's role in the shared Postgres)
#   - git-webhook-secret    (ns agent-platform)  [A13]
#       value = $GITEA_WEBHOOK_SECRET   (orchestrator webhook HMAC value)
#   - gitea-bot-token       (ns agent-platform)  [A13]
#       token = $GITEA_BOT_TOKEN        (worker branch push + PR token)
#   - slack-signing-secret  (ns agent-platform)  [A14]
#       value = $FAKE_SLACK_SIGNING_SECRET  (fake-Slack ↔ orchestrator v0 sign;
#                                            optional, empty = unsigned local hop)
#   - anthropic-api-key     (ns agent-platform)  [A15]
#       ANTHROPIC_API_KEY = $ANTHROPIC_API_KEY  (apikey-mode worker runtime auth;
#                                                empty is fine for the stub/smoke)
#
# NEVER:
#   - Copies .env.local into a ConfigMap or container image.
#   - Touches ANTHROPIC_API_KEY / runtime-auth secrets here. That's a separate
#     `claude-runtime-auth` secret seeded when worker plumbing lands (A10),
#     so we don't churn a secret that's not yet consumed.
#
# Usage:
#   ./local/scripts/seed-secrets.sh [path/to/.env.local]
#   (defaults to <repo-root>/.env.local)

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${1:-${REPO_ROOT}/.env.local}"

if [[ ! -f "${ENV_FILE}" ]]; then
  echo "ERROR: env file not found: ${ENV_FILE}" >&2
  echo "       Copy local/.env.local.example to .env.local and fill it in." >&2
  exit 1
fi

# Lift into env for the duration of this script. set -a auto-exports.
set -a
# shellcheck disable=SC1090
source "${ENV_FILE}"
set +a

# --- Helpers -------------------------------------------------------------

require() {
  local name="$1"
  if [[ -z "${!name:-}" ]]; then
    echo "ERROR: ${name} is not set in ${ENV_FILE}." >&2
    echo "       See local/.env.local.example for the expected keys." >&2
    exit 2
  fi
}

# urlencode <string> — percent-encode every byte that is not an RFC 3986
# "unreserved" character. Used on the user/password/db components of the DSN so
# that reserved chars (@ : / # ? % etc.) in a password don't corrupt URL parsing
# in golang-migrate / lib/pq. Pure bash, locale-safe (LC_ALL=C for byte-wise).
urlencode() {
  local s="$1" out="" i c
  local LC_ALL=C
  for (( i = 0; i < ${#s}; i++ )); do
    c="${s:i:1}"
    case "${c}" in
      [a-zA-Z0-9.~_-]) out+="${c}" ;;
      *) printf -v out '%s%%%02X' "${out}" "'${c}" ;;
    esac
  done
  printf '%s' "${out}"
}

# apply_secret <namespace> <secret-name> <key1=val1> [<key2=val2> ...]
#
# Emits the secret YAML via kubectl --dry-run=client and pipes into apply.
# This is the canonical "declarative secret" pattern — idempotent, and
# kubectl will diff against the cluster's current value to decide create
# vs update vs unchanged.
apply_secret() {
  local ns="$1"; shift
  local name="$1"; shift

  local -a literal_args=()
  for kv in "$@"; do
    literal_args+=("--from-literal=${kv}")
  done

  kubectl create secret generic "${name}" \
    --namespace="${ns}" \
    "${literal_args[@]}" \
    --dry-run=client -o yaml \
    | kubectl apply -f -
}

ensure_namespace() {
  local ns="$1"
  if ! kubectl get namespace "${ns}" >/dev/null 2>&1; then
    # seed-secrets runs before deploy.sh (which is what normally applies base/),
    # so on a FRESH cluster the namespaces don't exist yet. Apply the base
    # kustomization (just the namespace skeleton) ourselves — idempotent, so a
    # warm cluster is a no-op. Without this, `make smoke` fails from scratch and
    # only works on a cluster left warm by a prior deploy.
    echo "  namespace ${ns} missing — applying base namespaces (local/manifests/base/)"
    kubectl apply -k "${REPO_ROOT}/local/manifests/base/" >/dev/null
  fi
}

# --- Postgres (A6) -------------------------------------------------------

seed_postgres() {
  require POSTGRES_SUPERUSER_PASSWORD
  require POSTGRES_USER
  require POSTGRES_PASSWORD
  require POSTGRES_DB

  ensure_namespace agent-platform

  echo "→ postgres-credentials (agent-platform)"
  apply_secret agent-platform postgres-credentials \
    "postgres-password=${POSTGRES_SUPERUSER_PASSWORD}" \
    "password=${POSTGRES_PASSWORD}"

  # Postgres service DNS follows the Bitnami chart's naming convention:
  # <release>-postgresql.<ns>.svc.cluster.local. Release name is `postgres`
  # (set in bootstrap-platform.sh / local-setup-plan.md step 10).
  #
  # URL-encode the user/password/db so reserved chars (@ : / # ? %) in a
  # password don't break DSN parsing in the migrate Job. The host:port is a
  # fixed literal, so it needs no encoding.
  local enc_user enc_pass enc_db
  enc_user="$(urlencode "${POSTGRES_USER}")"
  enc_pass="$(urlencode "${POSTGRES_PASSWORD}")"
  enc_db="$(urlencode "${POSTGRES_DB}")"
  local dsn="postgres://${enc_user}:${enc_pass}@postgres-postgresql.agent-platform.svc.cluster.local:5432/${enc_db}?sslmode=disable"

  echo "→ postgres-dsn (agent-platform)"
  apply_secret agent-platform postgres-dsn \
    "DATABASE_URL=${dsn}"
}

# --- MinIO (A7) ----------------------------------------------------------

seed_minio() {
  require MINIO_ROOT_USER
  require MINIO_ROOT_PASSWORD

  ensure_namespace agent-platform

  # The MinIO chart's existingSecret expects exactly these key names
  # (rootUser / rootPassword — chart 5.x). bootstrap-minio.sh reads the same
  # secret to authenticate its `mc` Job.
  #
  # Client-side AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY for the blobstore
  # consumers are the same values, but they're not seeded here — nothing
  # consumes them until the orchestrator/dispatcher/worker Deployments land
  # (A13), and A6 set the precedent of not churning secrets ahead of their
  # consumer.
  echo "→ minio-credentials (agent-platform)"
  apply_secret agent-platform minio-credentials \
    "rootUser=${MINIO_ROOT_USER}" \
    "rootPassword=${MINIO_ROOT_PASSWORD}"
}

# --- Gitea (A8) ----------------------------------------------------------

seed_gitea() {
  require GITEA_ADMIN_USER
  require GITEA_ADMIN_PASSWORD
  require GITEA_DB_PASSWORD

  ensure_namespace agent-platform

  # gitea-admin-credentials: the chart's gitea.admin.existingSecret. Keys
  # username/password are the names the chart reads.
  echo "→ gitea-admin-credentials (agent-platform)"
  apply_secret agent-platform gitea-admin-credentials \
    "username=${GITEA_ADMIN_USER}" \
    "password=${GITEA_ADMIN_PASSWORD}"

  # gitea-postgres: the password for Gitea's dedicated `gitea` role in the
  # shared Postgres. Injected into the pod as GITEA__database__PASSWD (see
  # gitea-values.yaml) and used by bootstrap-platform.sh to CREATE the role.
  echo "→ gitea-postgres (agent-platform)"
  apply_secret agent-platform gitea-postgres \
    "password=${GITEA_DB_PASSWORD}"

  # GITEA_WEBHOOK_SECRET + the worker's Git bot token are seeded by
  # seed_orchestrator (A13), below — their consumers (orchestrator webhook
  # validation, worker push/PR) only landed then.
}

# --- Orchestrator + dispatcher (A13) -------------------------------------

seed_orchestrator() {
  require GITEA_WEBHOOK_SECRET
  # GITEA_BOT_TOKEN is intentionally NOT required: deploy.sh mints the real bot
  # token against the freshly-deployed Gitea and patches this secret before any
  # worker runs. On a fresh cluster .env.local has no token yet, so we seed an
  # empty placeholder here (deploy overwrites it). It's only present in a warm
  # .env.local because a prior deploy wrote it back.

  ensure_namespace agent-platform

  # git-webhook-secret: the HMAC value the orchestrator validates inbound Gitea
  # webhooks against (injected as GIT_WEBHOOK_SECRET_VALUE; harness-config's
  # GIT_WEBHOOK_SECRET holds this secret's *name*). Must match the `secret`
  # configured on the Gitea webhook.
  echo "→ git-webhook-secret (agent-platform)"
  apply_secret agent-platform git-webhook-secret \
    "value=${GITEA_WEBHOOK_SECRET}"

  # gitea-bot-token: the token each worker uses to push its branch and open the
  # PR (key `token`, read via GIT_TOKEN_SECRET_NAME in the worker Job). A Gitea
  # access token for the bot account with repo write scope.
  echo "→ gitea-bot-token (agent-platform)"
  apply_secret agent-platform gitea-bot-token \
    "token=${GITEA_BOT_TOKEN:-}"
}

# --- Runtime auth (apikey mode) ------------------------------------------

seed_runtime_auth() {
  ensure_namespace agent-platform

  # anthropic-api-key: the ANTHROPIC_API_KEY the dispatcher injects into worker
  # pods in RUNTIME_AUTH=apikey mode (secret name = the dispatcher's
  # ANTHROPIC_SECRET_NAME default). The stub adapter (smoke) never calls Claude,
  # so an empty value is fine — but the secret must EXIST or the worker pod
  # fails with CreateContainerConfigError. The full profile fills it with a real
  # key. Always created (empty allowed) so the secretKeyRef resolves.
  echo "→ anthropic-api-key (agent-platform)"
  apply_secret agent-platform anthropic-api-key \
    "ANTHROPIC_API_KEY=${ANTHROPIC_API_KEY:-}"
}

# --- fake-Slack (A14) ----------------------------------------------------

seed_fake_slack() {
  ensure_namespace agent-platform

  # slack-signing-secret: the v0 signing secret shared by fake-Slack (signs the
  # interactive callbacks it forwards) and the orchestrator (verifies them),
  # injected as SLACK_SIGNING_SECRET_VALUE; harness-config's SLACK_SIGNING_SECRET
  # holds this secret's *name*. OPTIONAL — an empty value runs the in-cluster
  # fake-Slack ↔ orchestrator hop unsigned (the local default). The secret is
  # always created so the Deployments' secretKeyRefs resolve.
  echo "→ slack-signing-secret (agent-platform)"
  apply_secret agent-platform slack-signing-secret \
    "value=${FAKE_SLACK_SIGNING_SECRET:-}"
}

# --- Dispatch ------------------------------------------------------------

main() {
  echo "Seeding secrets from ${ENV_FILE}"
  seed_postgres
  seed_minio
  seed_gitea
  seed_orchestrator
  seed_fake_slack
  seed_runtime_auth
  echo "Done."
}

main "$@"
