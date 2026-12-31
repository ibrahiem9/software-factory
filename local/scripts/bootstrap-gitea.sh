#!/usr/bin/env bash
# bootstrap-gitea.sh — seed Gitea (org/repo/agent-go label) and capture one
# live `issues.labeled` webhook payload to local/fixtures/gitea/issues-labeled.json.
#
# Flow (per local-setup-plan.md §"Gitea webhook fixture capture"):
#   1. Create org + repo + `agent-go` label via the Gitea API (idempotent).
#   2. Build + `k3d image import` the capture-shim, apply its manifest, and
#      point an `issues` webhook at http://capture-shim:9000/capture.
#   3. Open a test issue and apply the `agent-go` label → fires the webhook.
#   4. Read the captured body back (GET /captured via port-forward), pretty-
#      print it, and write the fixture.
#   5. Tear down the capture-shim + its webhook (leave the repo/label in place).
#
# The fixture is committed and capture is GATED: steps 2-5 run only when the
# fixture is missing or RECAPTURE_FIXTURE=1 is set. A routine run (the common
# case, including via bootstrap-platform.sh) only ensures the org/repo/label
# exist (step 1) and leaves the committed fixture untouched — so it never
# rebuilds the shim image or dirties the git tree. Re-capture explicitly when
# the Gitea chart's appVersion changes:
#   RECAPTURE_FIXTURE=1 ./local/scripts/bootstrap-gitea.sh   # then inspect the diff
# The orchestrator's webhook normalizer (A13) is written against this shape.
#
# Idempotent: org/repo/label/issue creation tolerate "already exists"; the
# capture-shim is delete-then-applied.
#
# Pre-reqs: Gitea Helm release healthy in agent-platform (bootstrap-platform.sh
# installs it before calling here); kubectl context = k3d-agent-local; curl +
# python3 always; docker + k3d only when (re)capturing (check-prereqs).

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# --- Canonical seed values -----------------------------------------------
# These MUST match the values used to capture the committed fixture, so a
# re-run reproduces a byte-identical payload (modulo timestamps/IDs).
ORG="agent-org"
REPO="demo-repo"
LABEL="agent-go"
LABEL_COLOR="#00aabb"
LABEL_DESC="agent-go trigger label"
ISSUE_TITLE="Add a hello endpoint"
ISSUE_BODY="Please add a GET /hello endpoint that returns HTTP 200."

NS=agent-platform
CLUSTER=agent-local
GITEA_SVC="gitea-http"
GITEA_PORT=3000
SHIM_IMAGE="capture-shim:local"
FIXTURE="${REPO_ROOT}/local/fixtures/gitea/issues-labeled.json"

# Capture (steps 2-5) is gated — see header. Force a re-capture with
# RECAPTURE_FIXTURE=1; otherwise an existing fixture is left as committed.
RECAPTURE="${RECAPTURE_FIXTURE:-0}"

# --- Context / pre-req guards --------------------------------------------
CTX="$(kubectl config current-context 2>/dev/null || true)"
if [[ "${CTX}" != "k3d-${CLUSTER}" ]]; then
  echo "ERROR: kubectl context is '${CTX}', expected 'k3d-${CLUSTER}'." >&2
  echo "       Run: ./local/scripts/cluster-up.sh" >&2
  exit 1
fi
# curl + python3 + kubectl are needed for org/repo/label seeding (step 1).
# docker + k3d are only needed when (re)capturing — guarded in that branch.
for bin in kubectl curl python3; do
  command -v "${bin}" >/dev/null 2>&1 || { echo "ERROR: ${bin} not found in PATH." >&2; exit 1; }
done

# Admin creds come from the seeded secret (not re-sourced from .env.local).
ADMIN_USER="$(kubectl -n "${NS}" get secret gitea-admin-credentials -o jsonpath='{.data.username}' | base64 -d)"
ADMIN_PASS="$(kubectl -n "${NS}" get secret gitea-admin-credentials -o jsonpath='{.data.password}' | base64 -d)"
if [[ -z "${ADMIN_USER}" || -z "${ADMIN_PASS}" ]]; then
  echo "ERROR: gitea-admin-credentials secret missing username/password. Run seed-secrets.sh." >&2
  exit 1
fi

# --- Port-forward to the Gitea API ---------------------------------------
# Cleaned up on exit (also kills the capture-shim forward if open).
PF_PIDS=()
cleanup() {
  for pid in "${PF_PIDS[@]:-}"; do kill "${pid}" >/dev/null 2>&1 || true; done
}
trap cleanup EXIT

echo "== Port-forwarding svc/${GITEA_SVC} =="
kubectl -n "${NS}" port-forward "svc/${GITEA_SVC}" "0:${GITEA_PORT}" >/tmp/gitea-pf.log 2>&1 &
PF_PIDS+=("$!")
# Resolve the random local port kubectl chose.
for _ in $(seq 1 30); do
  GITEA_LOCAL_PORT="$(sed -n 's/.*127.0.0.1:\([0-9]*\).*/\1/p' /tmp/gitea-pf.log | head -1)"
  [[ -n "${GITEA_LOCAL_PORT:-}" ]] && break
  sleep 1
done
[[ -n "${GITEA_LOCAL_PORT:-}" ]] || { echo "ERROR: gitea port-forward did not come up." >&2; exit 1; }
API="http://127.0.0.1:${GITEA_LOCAL_PORT}/api/v1"
AUTH=(-u "${ADMIN_USER}:${ADMIN_PASS}")
JSON=(-H "Content-Type: application/json")

# api_post <path> <json-body> — POST, tolerating 201 (created) and the
# "already exists" responses Gitea returns on re-runs: 422 (org) and 409
# (repo). Echoes the response body. Any other non-2xx aborts.
api_post() {
  local path="$1" body="$2" code
  local out; out="$(mktemp)"
  code="$(curl -sS -o "${out}" -w '%{http_code}' "${AUTH[@]}" "${JSON[@]}" -X POST "${API}${path}" -d "${body}")"
  case "${code}" in
    2*|409|422) cat "${out}"; rm -f "${out}"; return 0 ;;
    *) echo "ERROR: POST ${path} → HTTP ${code}: $(cat "${out}")" >&2; rm -f "${out}"; return 1 ;;
  esac
}

# --- 1. Org + repo + label -----------------------------------------------
echo "== Creating org/${ORG}, repo/${REPO}, label/${LABEL} =="
api_post "/orgs" "{\"username\":\"${ORG}\"}" >/dev/null
api_post "/orgs/${ORG}/repos" "{\"name\":\"${REPO}\",\"auto_init\":true,\"private\":false}" >/dev/null
# Labels have no natural unique key in the API, so creating twice would
# duplicate. Look it up first; create only if absent.
LABEL_ID="$(curl -sS "${AUTH[@]}" "${API}/repos/${ORG}/${REPO}/labels" \
  | python3 -c "import sys,json; xs=[l['id'] for l in json.load(sys.stdin) if l['name']=='${LABEL}']; print(xs[0] if xs else '')")"
if [[ -z "${LABEL_ID}" ]]; then
  LABEL_ID="$(api_post "/repos/${ORG}/${REPO}/labels" \
    "{\"name\":\"${LABEL}\",\"color\":\"${LABEL_COLOR}\",\"description\":\"${LABEL_DESC}\"}" \
    | python3 -c "import sys,json; print(json.load(sys.stdin)['id'])")"
fi
echo "  label id=${LABEL_ID}"

# --- Capture gate --------------------------------------------------------
# Steps 2-5 (re)capture the committed fixture. Skip them on a routine run so
# we don't rebuild the shim image or overwrite/dirty the committed fixture;
# org/repo/label (step 1, above) are always ensured. Force with
# RECAPTURE_FIXTURE=1, or when the fixture is missing entirely.
if [[ "${RECAPTURE}" != "1" && -f "${FIXTURE}" ]]; then
  echo "== Fixture present; skipping webhook capture =="
  echo "   ${FIXTURE}"
  echo "   (set RECAPTURE_FIXTURE=1 to rebuild the capture-shim and re-capture)"
  echo
  echo "Gitea bootstrap complete (org/repo/label ensured; fixture unchanged)."
  echo "  Org/repo:  ${ORG}/${REPO} (label '${LABEL}')"
  echo "  Gitea:     svc/${GITEA_SVC}.${NS}:${GITEA_PORT}"
  exit 0
fi

# Capture needs the container toolchain; only require it on this path.
for bin in docker k3d; do
  command -v "${bin}" >/dev/null 2>&1 \
    || { echo "ERROR: ${bin} not found in PATH (needed for fixture capture)." >&2; exit 1; }
done

# --- 2. capture-shim: build, import, deploy, point webhook ---------------
echo "== Building + importing ${SHIM_IMAGE} =="
docker build -q -t "${SHIM_IMAGE}" -f "${REPO_ROOT}/cmd/capture-shim/Dockerfile" "${REPO_ROOT}" >/dev/null
k3d image import "${SHIM_IMAGE}" -c "${CLUSTER}" >/dev/null

echo "== Deploying capture-shim =="
kubectl delete -f "${REPO_ROOT}/local/manifests/platform/capture-shim.yaml" --ignore-not-found --wait=true >/dev/null 2>&1 || true
kubectl apply -f "${REPO_ROOT}/local/manifests/platform/capture-shim.yaml"
kubectl -n "${NS}" rollout status deployment/capture-shim --timeout=120s

echo "== Pointing an 'issues' webhook at the capture-shim =="
api_post "/repos/${ORG}/${REPO}/hooks" \
  '{"type":"gitea","active":true,"events":["issues"],"config":{"url":"http://capture-shim:9000/capture","content_type":"json"}}' >/dev/null

# --- 3. Open + label a test issue ----------------------------------------
echo "== Opening + labeling a test issue =="
ISSUE_NUM="$(api_post "/repos/${ORG}/${REPO}/issues" \
  "{\"title\":\"${ISSUE_TITLE}\",\"body\":\"${ISSUE_BODY}\"}" \
  | python3 -c "import sys,json; print(json.load(sys.stdin)['number'])")"
api_post "/repos/${ORG}/${REPO}/issues/${ISSUE_NUM}/labels" "{\"labels\":[${LABEL_ID}]}" >/dev/null

# --- 4. Read the captured payload + write the fixture --------------------
echo "== Capturing payload from the capture-shim =="
kubectl -n "${NS}" port-forward svc/capture-shim "0:9000" >/tmp/shim-pf.log 2>&1 &
PF_PIDS+=("$!")
for _ in $(seq 1 30); do
  SHIM_PORT="$(sed -n 's/.*127.0.0.1:\([0-9]*\).*/\1/p' /tmp/shim-pf.log | head -1)"
  [[ -n "${SHIM_PORT:-}" ]] && break
  sleep 1
done
[[ -n "${SHIM_PORT:-}" ]] || { echo "ERROR: capture-shim port-forward did not come up." >&2; exit 1; }

# The webhook is async; poll until the shim has the body.
mkdir -p "$(dirname "${FIXTURE}")"
captured=""
for _ in $(seq 1 30); do
  if captured="$(curl -fsS "http://127.0.0.1:${SHIM_PORT}/captured" 2>/dev/null)"; then
    [[ -n "${captured}" ]] && break
  fi
  sleep 1
done
[[ -n "${captured}" ]] || { echo "ERROR: capture-shim never received the webhook." >&2; exit 1; }

printf '%s' "${captured}" | python3 -c "
import sys, json
d = json.load(sys.stdin)
assert d['action'] == 'label_updated', d['action']
assert any(l['name'] == '${LABEL}' for l in d['issue']['labels']), 'label missing'
with open('${FIXTURE}', 'w') as f:
    json.dump(d, f, indent=2, ensure_ascii=False)
    f.write('\n')
print('  wrote ${FIXTURE} (action=%s, repo=%s)' % (d['action'], d['repository']['full_name']))
"

# --- 5. Tear down the capture-shim ---------------------------------------
echo "== Tearing down capture-shim =="
kubectl delete -f "${REPO_ROOT}/local/manifests/platform/capture-shim.yaml" --ignore-not-found --wait=true >/dev/null 2>&1 || true
# Remove the capture webhook so the repo is left clean for the orchestrator
# (A13) to register its own. Match by the capture-shim target URL.
HOOK_ID="$(curl -sS "${AUTH[@]}" "${API}/repos/${ORG}/${REPO}/hooks" \
  | python3 -c "import sys,json; xs=[h['id'] for h in json.load(sys.stdin) if h.get('config',{}).get('url','').startswith('http://capture-shim:9000')]; print(xs[0] if xs else '')")"
if [[ -n "${HOOK_ID}" ]]; then
  curl -sS "${AUTH[@]}" -X DELETE "${API}/repos/${ORG}/${REPO}/hooks/${HOOK_ID}" >/dev/null
  echo "  removed capture webhook ${HOOK_ID}"
fi

echo
echo "Gitea bootstrap complete."
echo "  Org/repo:  ${ORG}/${REPO} (label '${LABEL}')"
echo "  Fixture:   ${FIXTURE}"
echo "  Gitea:     svc/${GITEA_SVC}.${NS}:${GITEA_PORT}"
