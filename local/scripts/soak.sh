#!/usr/bin/env bash
# soak.sh — sustained-load + cleanup verification on a warm cluster (objective
# A20). A deterministic wrapper around the SAME deploy path as smoke (stub
# profile), not a different environment (local-setup-plan.md §"Test depths").
# Assumes deploy.sh already stood the harness up (the Makefile `soak` target
# runs the full smoke bring-up first).
#
# Load (local-setup-plan.md §"Test depths"):
#   - SOAK_SERIAL (default 10) serial stub tasks      -> each must complete
#   - SOAK_CONCURRENT (default 2) concurrent stub tasks -> both must complete
#       (exercises the dispatcher's SELECT … FOR UPDATE SKIP LOCKED under contention)
#   - 1 approval-flow run: flip the dispatcher to STUB_OUTCOME=error so the run
#       reproduces error.jsonl -> task `blocked` -> the reconciler posts an
#       APPROVAL message to fake-Slack (approval=true). STUB_OUTCOME is a global
#       dispatcher env (not per-task), so this runs LAST, after the happy load,
#       and is restored to `happy` afterwards.
#
# Cleanup-verification assertions (what's checkable within the run window — the
# worker Job TTL is 1h, longer than a soak, so we assert reap-ABILITY, not reap):
#   - queue drains to zero: no tasks left in a non-terminal status
#   - no stuck leases: no job leased/running past its lease_expires_at
#   - every happy soak Job succeeded (the error run's Job is excluded — it fails by design)
#   - no orphaned worker pods: none stuck Running/Pending after the queue drained
#   - Gitea + MinIO still responsive after the load
#
# Writes a machine-readable result to ${SOAK_RESULT}. Exits non-zero on any
# failed assertion. Mechanics mirror smoke.sh.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"
NS="agent-platform"
SOAK_RESULT="${SOAK_RESULT:-${REPO_ROOT}/local/.soak-result.json}"
SOAK_SERIAL="${SOAK_SERIAL:-10}"
SOAK_CONCURRENT="${SOAK_CONCURRENT:-2}"
SOAK_TASK_TIMEOUT="${SOAK_TASK_TIMEOUT:-120}" # per-task terminal-wait budget (s)

if [[ -f "${ENV_FILE}" ]]; then
  set -a; # shellcheck disable=SC1090
  source "${ENV_FILE}"; set +a
fi

REPO_OWNER="${SMOKE_REPO_OWNER:-agent-org}"
REPO_NAME="${SMOKE_REPO_NAME:-demo-repo}"
TRIGGER_LABEL="${SMOKE_TRIGGER_LABEL:-agent-go}"
BUCKET="$(kubectl -n "${NS}" get configmap harness-config -o jsonpath='{.data.S3_BUCKET}')"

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
# APPROVAL_FLIPPED guards the cleanup-time STUB_OUTCOME restore: if the approval
# phase flips the dispatcher to STUB_OUTCOME=error and then dies under set -e
# before the inline restore, this trap puts it back to happy (best-effort, no
# rollout wait) so the dispatcher isn't left stuck on the error fixture.
APPROVAL_FLIPPED=false
cleanup() {
  for p in "${PF_PIDS[@]:-}"; do kill "${p}" >/dev/null 2>&1 || true; done
  if [[ "${APPROVAL_FLIPPED}" == true ]]; then
    kubectl -n "${NS}" set env deployment/dispatcher STUB_OUTCOME=happy >/dev/null 2>&1 || true
  fi
}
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

echo "== soak: setting up access =="
GITEA_PORT="$(forward gitea-http 3000 /tmp/soak-gitea-pf.log)"
SLACK_PORT="$(forward fake-slack 13000 /tmp/soak-slack-pf.log)"
GAPI="http://127.0.0.1:${GITEA_PORT}/api/v1"
GAUTH=(-u "${GITEA_ADMIN_USER}:${GITEA_ADMIN_PASSWORD}")

# Resolve the trigger label id once (re-used for every issue).
LABEL_ID="$(curl -fsS "${GAUTH[@]}" "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/labels" \
  | python3 -c "import sys,json;print(next(l['id'] for l in json.load(sys.stdin) if l['name']=='${TRIGGER_LABEL}'))")"

# trigger_issue <title> -> echoes the new issue number (creates issue, applies label).
trigger_issue() {
  local title="$1" num
  num="$(curl -fsS "${GAUTH[@]}" -H 'Content-Type: application/json' -X POST \
    "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/issues" \
    -d "{\"title\":\"${title}\",\"body\":\"soak run\"}" | python3 -c 'import sys,json;print(json.load(sys.stdin)["number"])')"
  curl -fsS "${GAUTH[@]}" -H 'Content-Type: application/json' -X POST \
    "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}/issues/${num}/labels" \
    -d "{\"labels\":[${LABEL_ID}]}" >/dev/null
  echo "${num}"
}

# wait_task <issue_number> <timeout_s> -> echoes "task_id|status" (status empty if no task).
wait_task() {
  local issue="$1" timeout="$2" start tid="" st=""
  start="$(date +%s)"
  while :; do
    tid="$(pg "SELECT id FROM tasks WHERE issue_number=${issue} ORDER BY created_at DESC LIMIT 1;" || true)"
    if [[ -n "${tid}" ]]; then
      st="$(pg "SELECT status FROM tasks WHERE id='${tid}';" || true)"
      case "${st}" in completed|blocked|halted_budget|cancelled) break ;; esac
    fi
    (( $(date +%s) - start > timeout )) && break
    sleep 2
  done
  echo "${tid}|${st}"
}

STAMP="$(pg "SELECT floor(extract(epoch from now()))::bigint;")"
declare -a HAPPY_TASKS=()

# --- serial load ---------------------------------------------------------
echo "== soak: ${SOAK_SERIAL} serial tasks =="
serial_done=0
for i in $(seq 1 "${SOAK_SERIAL}"); do
  num="$(trigger_issue "soak ${STAMP} serial #${i}")"
  IFS='|' read -r tid st <<<"$(wait_task "${num}" "${SOAK_TASK_TIMEOUT}")"
  echo "  serial #${i}: issue=${num} task=${tid} status=${st}"
  if [[ "${st}" == "completed" ]]; then serial_done=$((serial_done+1)); [[ -n "${tid}" ]] && HAPPY_TASKS+=("${tid}"); fi
done
if [[ "${serial_done}" -eq "${SOAK_SERIAL}" ]]; then record "serial_tasks_completed" pass "${serial_done}/${SOAK_SERIAL}"
else record "serial_tasks_completed" fail "${serial_done}/${SOAK_SERIAL} completed"; fi

# --- concurrent load -----------------------------------------------------
echo "== soak: ${SOAK_CONCURRENT} concurrent tasks =="
declare -a CONC_ISSUES=()
for i in $(seq 1 "${SOAK_CONCURRENT}"); do
  CONC_ISSUES+=("$(trigger_issue "soak ${STAMP} concurrent #${i}")")
done
echo "  fired issues: ${CONC_ISSUES[*]}"
conc_done=0
for num in "${CONC_ISSUES[@]}"; do
  IFS='|' read -r tid st <<<"$(wait_task "${num}" "${SOAK_TASK_TIMEOUT}")"
  echo "  concurrent: issue=${num} task=${tid} status=${st}"
  if [[ "${st}" == "completed" ]]; then conc_done=$((conc_done+1)); [[ -n "${tid}" ]] && HAPPY_TASKS+=("${tid}"); fi
done
if [[ "${conc_done}" -eq "${SOAK_CONCURRENT}" ]]; then record "concurrent_tasks_completed" pass "${conc_done}/${SOAK_CONCURRENT}"
else record "concurrent_tasks_completed" fail "${conc_done}/${SOAK_CONCURRENT} completed"; fi

# --- approval-flow run (STUB_OUTCOME=error -> blocked -> fake-Slack approval) --
# STUB_OUTCOME is a global dispatcher env, so flip it now (after the happy load),
# run one task, then restore. Guarded so a failure here records a fail but still
# lets the cleanup assertions run.
echo "== soak: approval-flow run (STUB_OUTCOME=error) =="
approval_ok=false; approval_detail="setup failed"
if kubectl -n "${NS}" set env deployment/dispatcher STUB_OUTCOME=error >/dev/null 2>&1 \
   && { APPROVAL_FLIPPED=true; kubectl -n "${NS}" rollout status deployment/dispatcher --timeout=90s >/dev/null 2>&1; }; then
  anum="$(trigger_issue "soak ${STAMP} approval (error outcome)")"
  IFS='|' read -r atid ast <<<"$(wait_task "${anum}" "${SOAK_TASK_TIMEOUT}")"
  echo "  approval: issue=${anum} task=${atid} status=${ast}"
  if [[ "${ast}" == "blocked" ]]; then
    # the reconciler posts an approval=true message on the blocked transition
    nappr="$(curl -fsS "http://127.0.0.1:${SLACK_PORT}/api/messages" \
      | python3 -c "import sys,json;print(sum(1 for m in json.load(sys.stdin) if m.get('task_id')=='${atid}' and m.get('approval')))" || echo 0)"
    if [[ "${nappr}" -ge 1 ]]; then approval_ok=true; approval_detail="task blocked + ${nappr} approval msg"
    else approval_detail="task blocked but no approval message in fake-Slack"; fi
  else
    approval_detail="task status='${ast}' (expected blocked)"
  fi
fi
# restore the happy default regardless of outcome
kubectl -n "${NS}" set env deployment/dispatcher STUB_OUTCOME=happy >/dev/null 2>&1 || true
kubectl -n "${NS}" rollout status deployment/dispatcher --timeout=90s >/dev/null 2>&1 || true
if [[ "${approval_ok}" == true ]]; then record "approval_flow_run" pass "${approval_detail}"
else record "approval_flow_run" fail "${approval_detail}"; fi

# --- cleanup verification ------------------------------------------------
echo "== soak: cleanup verification =="

# 1. queue drains to zero — no task left in a non-terminal status.
NSTUCK_TASKS="$(pg "SELECT count(*) FROM tasks WHERE status IN ('queued','in_progress','waiting_on_approval');" || echo -1)"
if [[ "${NSTUCK_TASKS}" == "0" ]]; then record "queue_drained" pass "no non-terminal tasks"
else record "queue_drained" fail "${NSTUCK_TASKS} task(s) still non-terminal"; fi

# 2. no stuck leases — no job leased/running past its lease.
NSTUCK_LEASES="$(pg "SELECT count(*) FROM jobs WHERE status IN ('leased','running') AND lease_expires_at IS NOT NULL AND lease_expires_at < now();" || echo -1)"
if [[ "${NSTUCK_LEASES}" == "0" ]]; then record "no_stuck_leases" pass "no expired-lease jobs in flight"
else record "no_stuck_leases" fail "${NSTUCK_LEASES} job(s) leased/running past lease"; fi

# 3. every happy soak Job succeeded (k8s). The error run's Job is excluded — it
#    fails by design. Check the worker Jobs for the happy task IDs.
if [[ "${#HAPPY_TASKS[@]}" -gt 0 ]]; then
  njobs=0 nsucc=0
  for tid in "${HAPPY_TASKS[@]}"; do
    jj="$(kubectl -n "${NS}" get jobs -l "agent-harness/task-id=${tid}" -o json 2>/dev/null)"
    njobs=$((njobs + $(echo "${jj}" | python3 -c 'import sys,json;print(len(json.load(sys.stdin)["items"]))') ))
    nsucc=$((nsucc + $(echo "${jj}" | python3 -c 'import sys,json;print(sum(1 for j in json.load(sys.stdin)["items"] if (j.get("status") or {}).get("succeeded",0)>=1))') ))
  done
  if [[ "${nsucc}" -eq "${#HAPPY_TASKS[@]}" && "${njobs}" -eq "${#HAPPY_TASKS[@]}" ]]; then
    record "all_happy_jobs_succeeded" pass "${nsucc}/${#HAPPY_TASKS[@]} Jobs succeeded"
  else record "all_happy_jobs_succeeded" fail "jobs=${njobs} succeeded=${nsucc} for ${#HAPPY_TASKS[@]} happy tasks"; fi
else record "all_happy_jobs_succeeded" fail "no happy tasks completed to check"; fi

# 4. no orphaned worker pods — none stuck Running/Pending now that the queue drained
#    (Succeeded/Failed pods are terminal and awaiting the 1h Job TTL — fine).
NACTIVE_PODS="$(kubectl -n "${NS}" get pods -l agent-harness/task-id \
  --field-selector=status.phase!=Succeeded -o json 2>/dev/null \
  | python3 -c 'import sys,json;print(sum(1 for p in json.load(sys.stdin)["items"] if p.get("status",{}).get("phase") in ("Running","Pending")))' || echo -1)"
if [[ "${NACTIVE_PODS}" == "0" ]]; then record "no_orphan_worker_pods" pass "no worker pods stuck Running/Pending"
else record "no_orphan_worker_pods" fail "${NACTIVE_PODS} worker pod(s) still Running/Pending"; fi

# 5. Gitea + MinIO still responsive after the load.
if curl -fsS "${GAUTH[@]}" -o /dev/null "${GAPI}/repos/${REPO_OWNER}/${REPO_NAME}"; then
  record "gitea_responsive" pass "Gitea API answered after load"
else record "gitea_responsive" fail "Gitea API did not answer"; fi
MC_IMAGE="docker.io/pgsty/minio:RELEASE.2026-08-04T00-00-00Z"
if kubectl -n "${NS}" run soak-mc-$$ --rm -i --restart=Never --image="${MC_IMAGE}" \
    --env="MINIO_ROOT_USER=${MINIO_ROOT_USER}" --env="MINIO_ROOT_PASSWORD=${MINIO_ROOT_PASSWORD}" \
    --command -- sh -c "mc alias set t http://minio.${NS}.svc.cluster.local:9000 \$MINIO_ROOT_USER \$MINIO_ROOT_PASSWORD >/dev/null 2>&1 && mc ls t/${BUCKET} >/dev/null 2>&1" >/dev/null 2>&1; then
  record "minio_responsive" pass "MinIO bucket listable after load"
else record "minio_responsive" fail "MinIO did not answer"; fi

# --- result file + exit --------------------------------------------------
{
  printf '{\n  "serial": %s, "concurrent": %s,\n' "${SOAK_SERIAL}" "${SOAK_CONCURRENT}"
  # shellcheck disable=SC2001
  printf '  "pass": %s, "fail": %s, "skip": %s,\n  "assertions": [\n    %s\n  ]\n}\n' \
    "${PASS}" "${FAIL}" "${SKIP}" "$(IFS=,; echo "${RESULTS[*]}" | sed 's/},{/},\n    {/g')"
} >"${SOAK_RESULT}"

echo
echo "== soak result: ${PASS} pass, ${FAIL} fail, ${SKIP} skip -> ${SOAK_RESULT} =="
if (( FAIL > 0 )); then echo "SOAK FAILED"; exit 1; fi
echo "SOAK PASSED"
