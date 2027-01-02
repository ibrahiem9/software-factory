#!/usr/bin/env bash
# full.sh — drive one task end-to-end with the REAL Claude runtime and assert the
# §4.2 "full" checklist (objective A18). Assumes `make full` ran the bring-up:
# deploy.sh installed kube-prometheus-stack, flipped the harness to
# RUNTIME_ADAPTER=claude + worker-full:local, and seeded the projects row +
# Gitea webhook. Mirrors smoke.sh's mechanics; the differences are the real
# runtime, the longer budget, and the metrics/usage assertions.
#
# Assertions (aws-local-test-plan.md §4.2):
#   1. task created from the Gitea labeled-issue event
#   2. the worker used the real Claude runtime (jobs.runtime_type=claude)
#   3. a PR exists in Gitea for the task branch
#   4. Postgres has session_usage rows for the task (real model usage)
#   5. MinIO has the run artifact(s) for the task
#   6. Grafana loads (/api/health database=ok)
#   7. Prometheus scraped orchestrator, dispatcher, AND worker metrics
#
# Writes a machine-readable result to ${FULL_RESULT}. Exits non-zero on any
# failed assertion or if the task doesn't complete within FULL_TIMEOUT.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"
NS="agent-platform"
OBS_NS="agent-observability"
FULL_RESULT="${FULL_RESULT:-${REPO_ROOT}/local/.full-result.json}"
FULL_TIMEOUT="${FULL_TIMEOUT:-1200}" # 20m — real Claude latency (§"Test depths")

if [[ -f "${ENV_FILE}" ]]; then
  set -a; # shellcheck disable=SC1090
  source "${ENV_FILE}"; set +a
fi

REPO_OWNER="${SMOKE_REPO_OWNER:-agent-org}"
REPO_NAME="${SMOKE_REPO_NAME:-demo-repo}"
TRIGGER_LABEL="${SMOKE_TRIGGER_LABEL:-agent-go}"
GRAFANA_ADMIN_USER="${GRAFANA_ADMIN_USER:-admin}"
GRAFANA_ADMIN_PASSWORD="${GRAFANA_ADMIN_PASSWORD:-admin}"
BUCKET="$(kubectl -n "${NS}" get configmap harness-config -o jsonpath='{.data.S3_BUCKET}')"
MC_IMAGE="docker.io/pgsty/minio:RELEASE.2026-08-04T00-00-00Z"
PROM_SVC="kube-prometheus-stack-prometheus"

PASS=0 FAIL=0 SKIP=0
declare -a RESULTS=()
record() { # name status detail
  RESULTS+=("{\"assertion\":\"$1\",\"status\":\"$2\",\"detail\":\"${3//\"/\'}\"}")
  case "$2" in
    pass) PASS=$((PASS+1)); echo "  ✅ $1 — $3" ;;
    skip) SKIP=$((SKIP+1)); echo "  ⏭  $1 — $3 (SKIP)" ;;
    *)    FAIL=$((FAIL+1)); echo "  ❌ $1 — $3" ;;
  esac
}

PF_PIDS=()
cleanup() { for p in "${PF_PIDS[@]:-}"; do kill "${p}" >/dev/null 2>&1 || true; done; }
trap cleanup EXIT INT TERM

forward() { # svc port logfile [namespace] -> echoes chosen local port
  local svc="$1" port="$2" log="$3" ns="${4:-${NS}}" lp=""
  kubectl -n "${ns}" port-forward "svc/${svc}" "0:${port}" >"${log}" 2>&1 &
  PF_PIDS+=("$!")
  for _ in $(seq 1 40); do
    lp="$(sed -n 's/.*127.0.0.1:\([0-9]*\) ->.*/\1/p' "${log}" | head -1)"
    [[ -n "${lp}" ]] && break; sleep 0.25
  done
  [[ -n "${lp}" ]] || { echo "ERROR: ${svc} port-forward did not come up" >&2; exit 1; }
  echo "${lp}"
}

pg() { kubectl -n "${NS}" exec -i postgres-postgresql-0 -- \
  env PGPASSWORD="${POSTGRES_PASSWORD}" psql -U "${POSTGRES_USER}" -d "${POSTGRES_DB}" -tA -c "$1"; }

# promq runs an instant query and prints the number of result series.
promq() { # promPort query -> series count
  curl -Gs "http://127.0.0.1:$1/api/v1/query" --data-urlencode "query=$2" \
    | python3 -c 'import sys,json;print(len((json.load(sys.stdin).get("data") or {}).get("result",[])))' 2>/dev/null || echo 0
}

echo "== full: setting up access =="
GITEA_PORT="$(forward gitea-http 3000 /tmp/full-gitea-pf.log)"
PROM_PORT="$(forward "${PROM_SVC}" 9090 /tmp/full-prom-pf.log "${OBS_NS}")"
GRAFANA_PORT="$(forward grafana 80 /tmp/full-grafana-pf.log "${OBS_NS}")"
GAPI="http://127.0.0.1:${GITEA_PORT}/api/v1"
GAUTH=(-u "${GITEA_ADMIN_USER}:${GITEA_ADMIN_PASSWORD}")

# --- seed the demo repo as a tiny Go module (idempotent) -----------------
# The repo is created with auto_init (README only). The full-profile checks run
# `go build ./...` / `go test ./...`, so the repo needs a real module + the
# "existing arithmetic helpers" the issue refers to. Seed them once on the
# default branch; later runs see go.mod and skip. Each file is committed via the
# Gitea contents API (a 422 means it already exists — benign).
echo "== full: ensuring demo repo is a Go module =="
put_file() { # path b64content message
  local path="$1" content="$2" msg="$3" code
  code="$(curl -sS -o /dev/null -w '%{http_code}' "${GAUTH[@]}" -H 'Content-Type: application/json' \
    -X POST "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/contents/${path}" \
    -d "{\"content\":\"${content}\",\"message\":\"${msg}\"}")"
  case "${code}" in
    201|200) echo "  + ${path}" ;;
    422)     echo "  = ${path} (exists)" ;;
    *)       echo "  ! ${path} (HTTP ${code})" >&2 ;;
  esac
}
if curl -fsS "${GAUTH[@]}" -o /dev/null "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/contents/go.mod" 2>/dev/null; then
  echo "  go.mod present — repo already a module"
else
  b64() { printf '%s' "$1" | base64 | tr -d '\n'; }
  put_file "go.mod" "$(b64 $'module demo-repo\n\ngo 1.21\n')" "chore: init Go module"
  put_file "mathutil/math.go" "$(b64 $'// Package mathutil holds small integer arithmetic helpers.\npackage mathutil\n\n// Add returns a + b.\nfunc Add(a, b int) int { return a + b }\n\n// Multiply returns a * b.\nfunc Multiply(a, b int) int { return a * b }\n')" "feat: arithmetic helpers"
  put_file "mathutil/math_test.go" "$(b64 $'package mathutil\n\nimport "testing"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatalf("Add(2,3)=%d, want 5", Add(2, 3))\n\t}\n}\n\nfunc TestMultiply(t *testing.T) {\n\tif Multiply(2, 3) != 6 {\n\t\tt.Fatalf("Multiply(2,3)=%d, want 6", Multiply(2, 3))\n\t}\n}\n')" "test: arithmetic helpers"
fi

# --- trigger: create a self-contained issue, then add the trigger label ----
echo "== full: creating issue + applying label '${TRIGGER_LABEL}' =="
STAMP="$(pg "SELECT floor(extract(epoch from now()))::bigint;")"
TITLE="full ${STAMP}: add a Subtract helper"
BODY="Add an exported \`Subtract(a, b int) int\` function that returns a - b, "
BODY+="alongside the existing arithmetic helpers in this module, with a matching "
BODY+="unit test. Keep the change minimal and idiomatic; make sure \`go build ./...\` "
BODY+="and \`go test ./...\` pass."
ISSUE_PAYLOAD="$(TITLE="${TITLE}" BODY="${BODY}" python3 -c 'import json,os;print(json.dumps({"title":os.environ["TITLE"],"body":os.environ["BODY"]}))')"
ISSUE_NUM="$(curl -fsS "${GAUTH[@]}" -H 'Content-Type: application/json' -X POST \
  "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/issues" -d "${ISSUE_PAYLOAD}" \
  | python3 -c 'import sys,json;print(json.load(sys.stdin)["number"])')"
echo "  issue #${ISSUE_NUM}"

LABEL_ID="$(curl -fsS "${GAUTH[@]}" "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/labels" \
  | python3 -c "import sys,json;print(next(l['id'] for l in json.load(sys.stdin) if l['name']=='${TRIGGER_LABEL}'))")"
curl -fsS "${GAUTH[@]}" -H 'Content-Type: application/json' -X POST \
  "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/issues/${ISSUE_NUM}/labels" \
  -d "{\"labels\":[${LABEL_ID}]}" >/dev/null
echo "  label applied (label_id=${LABEL_ID})"

# --- wait for the task to complete --------------------------------------
echo "== full: waiting for task completion (timeout ${FULL_TIMEOUT}s) =="
START="$(date +%s)"
TASK_ID="" TASK_STATUS=""
while :; do
  TASK_ID="$(pg "SELECT id FROM tasks WHERE issue_number=${ISSUE_NUM} ORDER BY created_at DESC LIMIT 1;" || true)"
  if [[ -n "${TASK_ID}" ]]; then
    TASK_STATUS="$(pg "SELECT status FROM tasks WHERE id='${TASK_ID}';" || true)"
    [[ "${TASK_STATUS}" == "completed" ]] && break
    case "${TASK_STATUS}" in blocked|halted_budget|cancelled)
      echo "  task reached terminal non-success: ${TASK_STATUS}"; break ;;
    esac
  fi
  if (( $(date +%s) - START > FULL_TIMEOUT )); then
    echo "  TIMEOUT after ${FULL_TIMEOUT}s (task_id='${TASK_ID}' status='${TASK_STATUS}')"; break
  fi
  sleep 5
done
ELAPSED=$(( $(date +%s) - START ))
TASK_BRANCH=""
[[ -n "${TASK_ID}" ]] && TASK_BRANCH="$(pg "SELECT branch_name FROM tasks WHERE id='${TASK_ID}';" || true)"
echo "  task_id=${TASK_ID} status=${TASK_STATUS} branch=${TASK_BRANCH} (waited ${ELAPSED}s)"

echo "== full: assertions =="

# 1. task created from the labeled-issue webhook
if [[ -n "${TASK_ID}" ]]; then record "task_created" pass "task ${TASK_ID} for issue #${ISSUE_NUM}"
else record "task_created" fail "no task row for issue #${ISSUE_NUM}"; fi

# 2. the worker used the real Claude runtime (dispatcher stamps jobs.runtime_type
#    from RUNTIME_ADAPTER). Proves the stub path was NOT taken.
if [[ -n "${TASK_ID}" ]]; then
  RT="$(pg "SELECT DISTINCT runtime_type FROM jobs WHERE task_id='${TASK_ID}';" || true)"
  if [[ "${RT}" == *claude* ]]; then record "runtime_claude" pass "jobs.runtime_type=${RT}"
  else record "runtime_claude" fail "runtime_type='${RT}' (expected claude)"; fi
else record "runtime_claude" fail "no task"; fi

# 3. a PR exists in Gitea for THIS task's branch
if [[ -n "${TASK_BRANCH}" ]]; then
  NPRS="$(curl -fsS "${GAUTH[@]}" "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/pulls?state=all&limit=50" \
    | python3 -c "import sys,json;print(sum(1 for p in json.load(sys.stdin) if (p.get('head') or {}).get('ref')=='${TASK_BRANCH}'))" || echo 0)"
  if [[ "${NPRS}" -ge 1 ]]; then record "pr_exists" pass "PR for ${TASK_BRANCH}"
  else record "pr_exists" fail "no PR with head ${TASK_BRANCH}"; fi
else record "pr_exists" fail "no task branch"; fi

# 4. Postgres has session_usage rows for the task (real model usage; the stub
#    writes none). Join session_usage -> sessions -> jobs by task.
if [[ -n "${TASK_ID}" ]]; then
  NUSAGE="$(pg "SELECT count(*) FROM session_usage su JOIN sessions s ON s.id=su.session_id JOIN jobs j ON j.id=s.job_id WHERE j.task_id='${TASK_ID}';" || echo 0)"
  if [[ "${NUSAGE}" -ge 1 ]]; then record "session_usage_rows" pass "${NUSAGE} session_usage row(s)"
  else record "session_usage_rows" fail "no session_usage rows for task"; fi
else record "session_usage_rows" fail "no task"; fi

# 5. MinIO has the run artifact(s) for the task
#    (artifacts/<namespace>/<task_id>/). The raw transcript-to-S3 dump is
#    Phase B (B0.1); Phase A writes the run summary.
if [[ -n "${TASK_ID}" ]]; then
  ART="$(kubectl -n "${NS}" run full-mc-$$ --rm -i --restart=Never --image="${MC_IMAGE}" \
    --env="MINIO_ROOT_USER=${MINIO_ROOT_USER}" --env="MINIO_ROOT_PASSWORD=${MINIO_ROOT_PASSWORD}" \
    --command -- sh -c "mc alias set t http://minio.${NS}.svc.cluster.local:9000 \$MINIO_ROOT_USER \$MINIO_ROOT_PASSWORD >/dev/null 2>&1 && mc ls -r t/${BUCKET}/artifacts/${NS}/${TASK_ID}/ 2>/dev/null" 2>/dev/null || true)"
  if [[ -n "${ART}" ]]; then record "artifact_in_minio" pass "artifacts/${NS}/${TASK_ID}/ present"
  else record "artifact_in_minio" fail "no object under artifacts/${NS}/${TASK_ID}/"; fi
else record "artifact_in_minio" fail "no task"; fi

# 6. Grafana loads. /api/health is unauthenticated and reports the DB status.
GHEALTH="$(curl -fsS "http://127.0.0.1:${GRAFANA_PORT}/api/health" \
  | python3 -c 'import sys,json;print(json.load(sys.stdin).get("database",""))' 2>/dev/null || echo "")"
if [[ "${GHEALTH}" == "ok" ]]; then record "grafana_loads" pass "database=ok"
else record "grafana_loads" fail "GET /api/health database='${GHEALTH}'"; fi

# 7. Prometheus scraped orchestrator, dispatcher, AND worker. Each component
#    exports a distinct series; over-time so a finished worker pod (target gone)
#    still counts within the retention window.
#    Poll: orchestrator/dispatcher land within a scrape interval of the monitors
#    applying, and a finished worker pod's samples persist in Prometheus's
#    retention window — but give all three up to ~2m to appear.
MISSING="orchestrator dispatcher worker"
for _ in $(seq 1 24); do
  MISSING=""
  [[ "$(promq "${PROM_PORT}" 'count_over_time(agent_orchestrator_reconcile_passes_total[1h])')" -ge 1 ]] || MISSING+="orchestrator "
  [[ "$(promq "${PROM_PORT}" 'count_over_time(agent_dispatcher_is_leader[1h])')" -ge 1 ]] || MISSING+="dispatcher "
  [[ "$(promq "${PROM_PORT}" 'max_over_time(agent_worker_up[1h])')" -ge 1 ]] || MISSING+="worker "
  [[ -z "${MISSING}" ]] && break
  sleep 5
done
if [[ -z "${MISSING}" ]]; then record "prometheus_scrapes" pass "orchestrator, dispatcher, worker all scraped"
else record "prometheus_scrapes" fail "no samples scraped from: ${MISSING}"; fi

# --- result file + exit --------------------------------------------------
{
  printf '{\n  "issue_number": %s,\n  "task_id": "%s",\n  "task_status": "%s",\n  "elapsed_seconds": %s,\n' \
    "${ISSUE_NUM}" "${TASK_ID}" "${TASK_STATUS}" "${ELAPSED}"
  # shellcheck disable=SC2001
  printf '  "pass": %s, "fail": %s, "skip": %s,\n  "assertions": [\n    %s\n  ]\n}\n' \
    "${PASS}" "${FAIL}" "${SKIP}" "$(IFS=,; echo "${RESULTS[*]}" | sed 's/},{/},\n    {/g')"
} >"${FULL_RESULT}"

echo
echo "== full result: ${PASS} pass, ${FAIL} fail, ${SKIP} skip (${ELAPSED}s) -> ${FULL_RESULT} =="
if (( FAIL > 0 )) || [[ "${TASK_STATUS}" != "completed" ]]; then
  echo "FULL FAILED"; exit 1
fi
if (( ELAPSED > 1200 )); then
  echo "WARNING: task completion took ${ELAPSED}s (> 20m target)"
fi
echo "FULL PASSED"
