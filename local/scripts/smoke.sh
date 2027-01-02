#!/usr/bin/env bash
# smoke.sh — drive one task end-to-end and assert the §4.1 checklist
# (objective A15). Assumes deploy.sh has stood up the harness (control plane up,
# projects row + Gitea webhook seeded, images imported).
#
# Flow: create an issue in the demo repo and add the trigger label -> the Gitea
# webhook posts issues/issue_label to the orchestrator -> a task is ingested ->
# the dispatcher creates one worker Job -> the worker (stub) clones, "runs",
# commits the task branch, opens a PR, writes a MinIO artifact, and the
# reconciler posts to fake-Slack and marks the task completed.
#
# Assertions (aws-local-test-plan.md §4.1):
#   1. task created from the Gitea labeled-issue event
#   2. exactly one worker Job for the task succeeds
#   3. a PR exists in Gitea
#   4. a run artifact exists in MinIO
#   5. a Slack-shaped message for the task exists in fake-Slack
#   6. Loki has structured logs for the task   [SKIPPED until A16]
#
# Writes a machine-readable result to ${SMOKE_RESULT}. Exits non-zero if any
# required assertion fails or the task doesn't complete within SMOKE_TIMEOUT.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"
NS="agent-platform"
SMOKE_RESULT="${SMOKE_RESULT:-${REPO_ROOT}/local/.smoke-result.json}"
SMOKE_TIMEOUT="${SMOKE_TIMEOUT:-120}" # seconds to wait for task completion

if [[ -f "${ENV_FILE}" ]]; then
  set -a; # shellcheck disable=SC1090
  source "${ENV_FILE}"; set +a
fi

REPO_OWNER="${SMOKE_REPO_OWNER:-agent-org}"
REPO_NAME="${SMOKE_REPO_NAME:-demo-repo}"
TRIGGER_LABEL="${SMOKE_TRIGGER_LABEL:-agent-go}"
BUCKET="$(kubectl -n "${NS}" get configmap harness-config -o jsonpath='{.data.S3_BUCKET}')"
MC_IMAGE="docker.io/pgsty/minio:RELEASE.2026-08-04T00-00-00Z"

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

# --- port-forwards (gitea + fake-slack), torn down on exit ---------------
PF_PIDS=()
cleanup() { for p in "${PF_PIDS[@]:-}"; do kill "${p}" >/dev/null 2>&1 || true; done; }
# INT/TERM too: bash skips the EXIT trap on an untrapped signal, so a `timeout`
# SIGTERM (or Ctrl-C) would otherwise orphan the port-forwards.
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

echo "== smoke: setting up access =="
GITEA_PORT="$(forward gitea-http 3000 /tmp/smoke-gitea-pf.log)"
SLACK_PORT="$(forward fake-slack 13000 /tmp/smoke-slack-pf.log)"
LOKI_PORT="$(forward loki 3100 /tmp/smoke-loki-pf.log agent-observability)"
GAPI="http://127.0.0.1:${GITEA_PORT}/api/v1"
GAUTH=(-u "${GITEA_ADMIN_USER}:${GITEA_ADMIN_PASSWORD}")

# --- trigger: create an issue, then add the trigger label ----------------
echo "== smoke: creating issue + applying label '${TRIGGER_LABEL}' =="
STAMP="$(pg "SELECT floor(extract(epoch from now()))::bigint;")"
TITLE="smoke ${STAMP}: add a hello endpoint"
ISSUE_NUM="$(curl -fsS "${GAUTH[@]}" -H 'Content-Type: application/json' -X POST \
  "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/issues" \
  -d "{\"title\":\"${TITLE}\",\"body\":\"smoke run\"}" | python3 -c 'import sys,json;print(json.load(sys.stdin)["number"])')"
echo "  issue #${ISSUE_NUM}"

# Resolve the trigger label id, then attach it (fires issue_label -> webhook).
LABEL_ID="$(curl -fsS "${GAUTH[@]}" "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/labels" \
  | python3 -c "import sys,json;print(next(l['id'] for l in json.load(sys.stdin) if l['name']=='${TRIGGER_LABEL}'))")"
curl -fsS "${GAUTH[@]}" -H 'Content-Type: application/json' -X POST \
  "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/issues/${ISSUE_NUM}/labels" \
  -d "{\"labels\":[${LABEL_ID}]}" >/dev/null
echo "  label applied (label_id=${LABEL_ID})"

# --- wait for the task to complete --------------------------------------
echo "== smoke: waiting for task completion (timeout ${SMOKE_TIMEOUT}s) =="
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
  if (( $(date +%s) - START > SMOKE_TIMEOUT )); then
    echo "  TIMEOUT after ${SMOKE_TIMEOUT}s (task_id='${TASK_ID}' status='${TASK_STATUS}')"; break
  fi
  sleep 2
done
ELAPSED=$(( $(date +%s) - START ))
# The orchestrator-computed task branch (the PR head we assert on).
TASK_BRANCH=""
[[ -n "${TASK_ID}" ]] && TASK_BRANCH="$(pg "SELECT branch_name FROM tasks WHERE id='${TASK_ID}';" || true)"
echo "  task_id=${TASK_ID} status=${TASK_STATUS} branch=${TASK_BRANCH} (waited ${ELAPSED}s)"

# --- assertions ----------------------------------------------------------
echo "== smoke: assertions =="

# 1. task created from the labeled-issue webhook
if [[ -n "${TASK_ID}" ]]; then record "task_created" pass "task ${TASK_ID} for issue #${ISSUE_NUM}"
else record "task_created" fail "no task row for issue #${ISSUE_NUM}"; fi

# 2. exactly one worker Job for the task succeeded. The Job's .status.succeeded
#    is eventually-consistent: the task can show completed (the worker wrote its
#    own result_code) a beat before the Job controller records succeeded=1, so
#    poll briefly rather than reading once.
NJOBS=0 NSUCC=0
if [[ -n "${TASK_ID}" ]]; then
  for _ in $(seq 1 15); do
    JOBS_JSON="$(kubectl -n "${NS}" get jobs -l "agent-harness/task-id=${TASK_ID}" -o json)"
    NJOBS="$(echo "${JOBS_JSON}" | python3 -c 'import sys,json;print(len(json.load(sys.stdin)["items"]))')"
    NSUCC="$(echo "${JOBS_JSON}" | python3 -c 'import sys,json;print(sum(1 for j in json.load(sys.stdin)["items"] if (j.get("status") or {}).get("succeeded",0)>=1))')"
    [[ "${NSUCC}" -ge 1 ]] && break
    sleep 1
  done
  if [[ "${NJOBS}" == "1" && "${NSUCC}" == "1" ]]; then record "worker_job_succeeded" pass "1 Job, succeeded"
  else record "worker_job_succeeded" fail "jobs=${NJOBS} succeeded=${NSUCC}"; fi
else record "worker_job_succeeded" fail "no task"; fi

# 3. a PR exists in Gitea FOR THIS TASK's branch (not just any PR — re-runs
#    leave older PRs around, so match the head ref to avoid a false positive).
if [[ -n "${TASK_BRANCH}" ]]; then
  NPRS="$(curl -fsS "${GAUTH[@]}" "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/pulls?state=all&limit=50" \
    | python3 -c "import sys,json;print(sum(1 for p in json.load(sys.stdin) if (p.get('head') or {}).get('ref')=='${TASK_BRANCH}'))" || echo 0)"
  if [[ "${NPRS}" -ge 1 ]]; then record "pr_exists" pass "PR for ${TASK_BRANCH}"
  else record "pr_exists" fail "no PR with head ${TASK_BRANCH}"; fi
else record "pr_exists" fail "no task branch"; fi

# 4. a run artifact exists in MinIO (artifacts/<namespace>/<task_id>/)
if [[ -n "${TASK_ID}" ]]; then
  ART="$(kubectl -n "${NS}" run smoke-mc-$$ --rm -i --restart=Never --image="${MC_IMAGE}" \
    --env="MINIO_ROOT_USER=${MINIO_ROOT_USER}" --env="MINIO_ROOT_PASSWORD=${MINIO_ROOT_PASSWORD}" \
    --command -- sh -c "mc alias set t http://minio.${NS}.svc.cluster.local:9000 \$MINIO_ROOT_USER \$MINIO_ROOT_PASSWORD >/dev/null 2>&1 && mc ls -r t/${BUCKET}/artifacts/${NS}/${TASK_ID}/ 2>/dev/null" 2>/dev/null || true)"
  if [[ -n "${ART}" ]]; then record "artifact_in_minio" pass "artifacts/${NS}/${TASK_ID}/ present"
  else record "artifact_in_minio" fail "no object under artifacts/${NS}/${TASK_ID}/"; fi
else record "artifact_in_minio" fail "no task"; fi

# 5. a Slack-shaped message for the task exists in fake-Slack
if [[ -n "${TASK_ID}" ]]; then
  NMSG="$(curl -fsS "http://127.0.0.1:${SLACK_PORT}/api/messages" \
    | python3 -c "import sys,json;print(sum(1 for m in json.load(sys.stdin) if m.get('task_id')=='${TASK_ID}'))" || echo 0)"
  if [[ "${NMSG}" -ge 1 ]]; then record "fake_slack_message" pass "${NMSG} message(s) for task"
  else record "fake_slack_message" fail "no fake-Slack message for task"; fi
else record "fake_slack_message" fail "no task"; fi

# 6. Loki has the task's structured logs. Fluent Bit ships the worker's JSON
#    stdout (which carries task_id) to Loki; query by task_id. Poll briefly —
#    tail+ship+ingest has a few seconds of latency. NB: the worker runs in
#    ${NS} (agent-platform), not the §4.1-literal agent-workers-local — the
#    worker-namespace move is a separate concern (noted since A13/A15).
NHITS=0
if [[ -n "${TASK_ID}" ]]; then
  QUERY="{namespace=\"${NS}\"} | json | task_id=\"${TASK_ID}\""
  for _ in $(seq 1 20); do
    START_NS=$(( ($(date +%s) - 3600) * 1000000000 ))
    END_NS=$(( $(date +%s) * 1000000000 ))
    NHITS="$(curl -Gs "http://127.0.0.1:${LOKI_PORT}/loki/api/v1/query_range" \
      --data-urlencode "query=${QUERY}" --data-urlencode "limit=5" \
      --data-urlencode "start=${START_NS}" --data-urlencode "end=${END_NS}" \
      | python3 -c 'import sys,json;print(sum(len(s.get("values",[])) for s in (json.load(sys.stdin).get("data") or {}).get("result",[])))' 2>/dev/null || echo 0)"
    [[ "${NHITS}" -ge 1 ]] && break
    sleep 2
  done
  if [[ "${NHITS}" -ge 1 ]]; then record "loki_structured_logs" pass "${NHITS} log line(s) for task in Loki"
  else record "loki_structured_logs" fail "no Loki logs with task_id=${TASK_ID} in ${NS}"; fi
else record "loki_structured_logs" fail "no task"; fi

# --- result file + exit --------------------------------------------------
{
  printf '{\n  "issue_number": %s,\n  "task_id": "%s",\n  "task_status": "%s",\n  "elapsed_seconds": %s,\n' \
    "${ISSUE_NUM}" "${TASK_ID}" "${TASK_STATUS}" "${ELAPSED}"
  # shellcheck disable=SC2001  # sed inserts a newline+indent between objects
  printf '  "pass": %s, "fail": %s, "skip": %s,\n  "assertions": [\n    %s\n  ]\n}\n' \
    "${PASS}" "${FAIL}" "${SKIP}" "$(IFS=,; echo "${RESULTS[*]}" | sed 's/},{/},\n    {/g')"
} >"${SMOKE_RESULT}"

echo
echo "== smoke result: ${PASS} pass, ${FAIL} fail, ${SKIP} skip (${ELAPSED}s) -> ${SMOKE_RESULT} =="
if (( FAIL > 0 )) || [[ "${TASK_STATUS}" != "completed" ]]; then
  echo "SMOKE FAILED"; exit 1
fi
if (( ELAPSED > 90 )); then
  echo "WARNING: task completion took ${ELAPSED}s (> 90s target)"
fi
echo "SMOKE PASSED"
