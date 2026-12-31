#!/usr/bin/env bash
# deploy.sh — stand up the full local harness and the smoke prerequisites
# (objective A15). Composes the existing platform bootstrap, then adds the
# pieces the end-to-end run needs that the per-service bootstraps don't:
#
#   1. bootstrap-platform.sh — helm (postgres/minio/gitea), base + platform
#      manifests (orchestrator/dispatcher/fake-slack Deployments + migrate Job),
#      MinIO bucket, Gitea org/repo/label. (Idempotent.)
#   2. Wait for the harness Deployments to be Available.
#   3. Seed the `projects` row mapping the demo repo (task ingestion needs it).
#   4. Configure the Gitea -> orchestrator webhook so a labeled issue ingests.
#
# Assumes build-images.sh has imported orchestrator/dispatcher/worker/fake-slack
# images into the cluster. Idempotent: safe to re-run (the 30s warm re-run path).
#
# Usage: ./local/scripts/deploy.sh

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"
NS="agent-platform"
OBS_NS="agent-observability"
# Profile gate (A18). Only LOCAL_PROFILE=full installs kube-prometheus-stack and
# flips the harness to the real-Claude runtime; the default (smoke) never does,
# keeping the 4GB/2-core target. `make smoke` exports smoke; `make full` exports full.
LOCAL_PROFILE="${LOCAL_PROFILE:-smoke}"

if [[ -f "${ENV_FILE}" ]]; then
  set -a
  # shellcheck disable=SC1090
  source "${ENV_FILE}"
  set +a
fi

# Repo coordinates — keep in sync with bootstrap-gitea.sh (org/repo/label).
REPO_OWNER="${SMOKE_REPO_OWNER:-agent-org}"
REPO_NAME="${SMOKE_REPO_NAME:-demo-repo}"
TRIGGER_LABEL="${SMOKE_TRIGGER_LABEL:-agent-go}"
# Per-project toolchain overrides (B8c). Empty → NULL → the dispatcher's global
# WORKER_IMAGE / CHECK_COMMANDS. A Python repo sets e.g.
# PROJECT_WORKER_IMAGE=worker-full-py:local and
# PROJECT_CHECK_COMMANDS="pip install -e . ; pytest -q". Values must not contain
# a single quote (they are interpolated into the seed INSERT below).
PROJECT_WORKER_IMAGE="${PROJECT_WORKER_IMAGE:-}"
PROJECT_CHECK_COMMANDS="${PROJECT_CHECK_COMMANDS:-}"
ORCH_WEBHOOK_URL="http://orchestrator.${NS}.svc.cluster.local:8080/git/webhook"

# --- 1. Platform bootstrap ----------------------------------------------
echo "== deploy: platform bootstrap =="
"${REPO_ROOT}/local/scripts/bootstrap-platform.sh"

# --- 1.5 Observability: Loki + Fluent Bit (A16) -------------------------
# The smoke profile asserts Loki has the task's logs (§4.1 #6). Loki (log
# store) + Fluent Bit (DaemonSet shipper) live in agent-observability.
echo "== deploy: Loki + Fluent Bit (${OBS_NS}) =="
helm repo add grafana https://grafana.github.io/helm-charts >/dev/null 2>&1 || true
helm repo update grafana >/dev/null
helm upgrade --install loki grafana/loki --version 6.55.0 \
  --namespace "${OBS_NS}" --create-namespace \
  --values "${REPO_ROOT}/local/charts/values/loki-values.yaml"
kubectl -n "${OBS_NS}" rollout status statefulset/loki --timeout=300s
helm upgrade --install fluent-bit \
  oci://ghcr.io/fluent/helm-charts/fluent-bit-collector --version 1.0.0 \
  --namespace "${OBS_NS}" --create-namespace \
  --values "${REPO_ROOT}/local/charts/values/fluent-bit-values.yaml"
kubectl -n "${OBS_NS}" rollout status daemonset/fluent-bit --timeout=180s

# --- 1.6 Full profile only: Prometheus/Grafana + real-Claude switch (A18) ---
# Installed ONLY for LOCAL_PROFILE=full. The default smoke profile stops here
# (no metrics stack — keeps the laptop target). See local-setup-plan.md
# §"Stack summary" + the resource-budget table.
if [[ "${LOCAL_PROFILE}" == "full" ]]; then
  echo "== deploy: LOCAL_PROFILE=full — kube-prometheus-stack + real Claude (${OBS_NS}) =="

  # Grafana admin creds (referenced by kube-prometheus-stack-values.yaml's
  # grafana.admin.existingSecret). Local defaults; override via .env.local.
  GRAFANA_ADMIN_USER="${GRAFANA_ADMIN_USER:-admin}"
  GRAFANA_ADMIN_PASSWORD="${GRAFANA_ADMIN_PASSWORD:-admin}"
  kubectl create namespace "${OBS_NS}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n "${OBS_NS}" create secret generic grafana-admin \
    --from-literal=admin-user="${GRAFANA_ADMIN_USER}" \
    --from-literal=admin-password="${GRAFANA_ADMIN_PASSWORD}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null 2>&1 || true
  helm repo update prometheus-community >/dev/null
  # Release name MUST stay kube-prometheus-stack so the Prometheus Service
  # resolves as kube-prometheus-stack-prometheus (full.sh / §4.2).
  helm upgrade --install kube-prometheus-stack \
    prometheus-community/kube-prometheus-stack --version 84.3.0 \
    --namespace "${OBS_NS}" --create-namespace \
    --values "${REPO_ROOT}/local/charts/values/kube-prometheus-stack-values.yaml"
  kubectl -n "${OBS_NS}" rollout status deployment/kube-prometheus-stack-operator --timeout=300s
  # The Prometheus + Grafana workloads are created by the operator a moment after
  # the chart applies; wait for them by label rather than a fixed name.
  kubectl -n "${OBS_NS}" rollout status deployment/grafana --timeout=300s
  # Soft wait (the StatefulSet pod name is release-dependent); if it doesn't go
  # ready, say so loudly rather than silently applying monitors with no live
  # target — full.sh's prometheus_scrapes poll then has the only safety net.
  kubectl -n "${OBS_NS}" wait --for=condition=ready pod \
    -l app.kubernetes.io/name=prometheus --timeout=300s \
    || echo "WARNING: Prometheus pod not ready after 300s; continuing (scrape assertion may need its full retry budget)" >&2

  # Now that the monitoring.coreos.com CRDs exist, apply the harness monitors.
  echo "== deploy: applying ServiceMonitor/PodMonitor (full) =="
  kubectl apply -k "${REPO_ROOT}/local/manifests/observability"

  # Flip the harness to the real-Claude runtime: RUNTIME_ADAPTER=claude in the
  # shared config + the full worker image on the dispatcher, then restart the
  # control plane so new tasks dispatch claude jobs with worker-full:local.
  # Guard the image swap: if worker-full wasn't built/imported (e.g. `make deploy`
  # run standalone instead of `make full`), fail with a clear message rather than
  # a later cryptic ImagePullBackOff on the worker Job.
  if ! docker image inspect worker-full:local >/dev/null 2>&1; then
    echo "ERROR: worker-full:local not found — run 'make full' (or LOCAL_PROFILE=full make build-images) so the real-Claude worker image is built and imported." >&2
    exit 1
  fi
  echo "== deploy: switching harness to RUNTIME_ADAPTER=claude + worker-full:local =="
  kubectl -n "${NS}" patch configmap harness-config --type merge \
    -p '{"data":{"RUNTIME_ADAPTER":"claude"}}'
  kubectl -n "${NS}" set env deployment/dispatcher WORKER_IMAGE=worker-full:local
  kubectl -n "${NS}" rollout restart deployment/orchestrator deployment/dispatcher
fi

# --- 2. Wait for the harness control plane ------------------------------
echo "== deploy: waiting for harness Deployments =="
for d in orchestrator dispatcher fake-slack; do
  if ! kubectl -n "${NS}" rollout status "deployment/${d}" --timeout=120s; then
    echo "ERROR: ${d} did not become ready; collecting rollout diagnostics." >&2
    kubectl -n "${NS}" get pods -l "app.kubernetes.io/name=${d}" -o wide || true
    kubectl -n "${NS}" describe pods -l "app.kubernetes.io/name=${d}" || true
    kubectl -n "${NS}" logs "deployment/${d}" --all-containers --tail=100 || true
    kubectl -n "${NS}" logs "deployment/${d}" --all-containers --previous --tail=100 || true
    kubectl -n "${NS}" get events --sort-by=.lastTimestamp | tail -40 || true
    exit 1
  fi
done

# --- 3. Seed the projects row -------------------------------------------
# Task ingestion resolves the repo via projects.repo_full_name; without a row
# the orchestrator acks the webhook but ingests nothing (ErrProjectNotFound).
echo "== deploy: seeding projects row (${REPO_OWNER}/${REPO_NAME} -> ${NS}) =="
PG_POD="postgres-postgresql-0"
kubectl -n "${NS}" exec -i "${PG_POD}" -- \
  env PGPASSWORD="${POSTGRES_PASSWORD}" psql -U "${POSTGRES_USER}" -d "${POSTGRES_DB}" -v ON_ERROR_STOP=1 -c \
  "INSERT INTO projects (id, repo_full_name, namespace, trigger_label, worker_image, check_commands)
   VALUES (gen_random_uuid(), '${REPO_OWNER}/${REPO_NAME}', '${NS}', '${TRIGGER_LABEL}',
           NULLIF('${PROJECT_WORKER_IMAGE}', ''), NULLIF('${PROJECT_CHECK_COMMANDS}', ''))
   ON CONFLICT (repo_full_name, namespace) DO UPDATE SET
       trigger_label  = EXCLUDED.trigger_label,
       worker_image   = EXCLUDED.worker_image,
       check_commands = EXCLUDED.check_commands;"

# --- 4. Gitea setup: mint the bot token + configure the webhook ---------
# Both need the Gitea API, so they share one port-forward. The bot token is
# minted here (not in .env.local) because it must be a real token against the
# freshly-deployed Gitea; we patch the gitea-bot-token secret with it so the
# worker's push/PR auth works (overriding the placeholder seed-secrets wrote).
echo "== deploy: Gitea setup (bot token + webhook) =="
gitea_setup() {
  local gitea_svc="gitea-http" gitea_port="3000" local_port api auth pf_pid
  kubectl -n "${NS}" port-forward "svc/${gitea_svc}" "0:${gitea_port}" >/tmp/gitea-deploy-pf.log 2>&1 &
  pf_pid=$!
  # Clean up the forward on normal return AND on interrupt (Ctrl-C mid-mint).
  trap 'kill "${pf_pid}" >/dev/null 2>&1 || true' RETURN INT TERM
  for _ in $(seq 1 40); do
    local_port="$(sed -n 's/.*127.0.0.1:\([0-9]*\) ->.*/\1/p' /tmp/gitea-deploy-pf.log | head -1)"
    [[ -n "${local_port}" ]] && break
    sleep 0.3
  done
  [[ -n "${local_port}" ]] || { echo "ERROR: gitea port-forward did not come up" >&2; return 1; }
  api="http://127.0.0.1:${local_port}/api/v1"
  auth=(-u "${GITEA_ADMIN_USER}:${GITEA_ADMIN_PASSWORD}")

  # 4a. Mint a bot access token (the admin acts as the bot in local mode).
  # Delete an existing same-named token first so re-runs don't 400 on a dup.
  local tok_name="agent-harness-bot" admin="${GITEA_ADMIN_USER}"
  curl -sS "${auth[@]}" -X DELETE "${api}/users/${admin}/tokens/${tok_name}" >/dev/null 2>&1 || true
  local tok
  tok="$(curl -sS "${auth[@]}" -H 'Content-Type: application/json' -X POST \
    "${api}/users/${admin}/tokens" \
    -d "{\"name\":\"${tok_name}\",\"scopes\":[\"write:repository\",\"write:issue\",\"write:user\"]}" \
    | python3 -c 'import sys,json;print(json.load(sys.stdin).get("sha1",""))')"
  if [[ -z "${tok}" ]]; then
    echo "ERROR: failed to mint Gitea bot token" >&2; return 1
  fi
  kubectl -n "${NS}" create secret generic gitea-bot-token \
    --from-literal=token="${tok}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  echo "  bot token minted + gitea-bot-token secret patched"

  # Point the orchestrator's GIT_TOKEN at the SAME bot-token secret the worker
  # uses (GIT_TOKEN_SECRET_NAME), so the B5 PR-open approval gate's
  # orchestrator-opens-PR path is authenticated. The orchestrator Deployment is a
  # static manifest that can't interpolate the ConfigMap value into a
  # secretKeyRef name, so reconcile it here (it defaults to the GitHub-mode
  # 'git-bot-token'; in the local Gitea profile the token lives in
  # 'gitea-bot-token'). The env change rolls the orchestrator, which then loads
  # the token at startup and builds its PR provider.
  local token_secret
  token_secret="$(kubectl -n "${NS}" get configmap harness-config -o jsonpath='{.data.GIT_TOKEN_SECRET_NAME}')"
  if [[ -n "${token_secret}" ]]; then
    kubectl -n "${NS}" patch deployment orchestrator --type strategic -p \
      "{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"orchestrator\",\"env\":[{\"name\":\"GIT_TOKEN\",\"valueFrom\":{\"secretKeyRef\":{\"name\":\"${token_secret}\",\"key\":\"token\",\"optional\":true}}}]}]}}}}" >/dev/null
    kubectl -n "${NS}" rollout status deployment/orchestrator --timeout=120s >/dev/null
    echo "  orchestrator GIT_TOKEN -> ${token_secret} (PR-approval provider)"
  fi

  # 4b. Webhook -> orchestrator (idempotent).
  if curl -fsS "${auth[@]}" "${api}/repos/${REPO_OWNER}/${REPO_NAME}/hooks" \
       | grep -q "${ORCH_WEBHOOK_URL}"; then
    echo "  webhook already present — skipping"
    return 0
  fi
  local body code
  body="$(cat <<JSON
{"type":"gitea","active":true,"events":["issues","issue_label"],
 "config":{"url":"${ORCH_WEBHOOK_URL}","content_type":"json","secret":"${GITEA_WEBHOOK_SECRET}"}}
JSON
)"
  code="$(curl -sS -o /tmp/gitea-hook.out -w '%{http_code}' "${auth[@]}" \
    -H 'Content-Type: application/json' -X POST \
    "${api}/repos/${REPO_OWNER}/${REPO_NAME}/hooks" -d "${body}")"
  if [[ "${code}" != "201" && "${code}" != "200" ]]; then
    echo "ERROR: webhook create failed (HTTP ${code}): $(cat /tmp/gitea-hook.out)" >&2
    return 1
  fi
  echo "  webhook created -> ${ORCH_WEBHOOK_URL}"
}
gitea_setup

echo
echo "Deploy complete. Harness control plane is up; webhook + projects row seeded."
