#!/usr/bin/env bash
# check-prereqs.sh — validate host environment for local-mode bring-up.
#
# Exit codes:
#   0  all checks passed
#   1  a required tool is missing
#   2  a version is below the minimum
#   3  a mode-specific env assertion failed (apikey or host-mount)
#
# Mode selection: reads RUNTIME_AUTH from env or .env.local (default: apikey).
#   apikey      → asserts ANTHROPIC_API_KEY is set
#   host-mount  → validates `claude -p "ping"` succeeds against the host CLI
#
# Tool versions are pinned in local/.tool-versions. Enforcement is per-tool:
#   exact match  : k3d, tilt   (config-schema / dev-loop coupled)
#   minimum (>=) : go, kubectl, helm   (backward-compatible runtimes)
# tilt + air are optional (Tilt inner loop, A19) — skipped with a warning if
# absent; `make dev-tools` installs both at their pins.
# docker is a daemon, not in .tool-versions; enforced as an inline minimum.

set -euo pipefail

# Project root (script lives at local/scripts/).
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENV_FILE="${REPO_ROOT}/.env.local"

# --- Load .env.local if present so RUNTIME_AUTH / API key checks see it.
if [[ -f "${ENV_FILE}" ]]; then
  # shellcheck disable=SC1090
  set -a; source "${ENV_FILE}"; set +a
fi

RUNTIME_AUTH="${RUNTIME_AUTH:-apikey}"

# --- Version pins. Source of truth is local/.tool-versions (see A5).
TOOL_VERSIONS_FILE="${REPO_ROOT}/local/.tool-versions"
MIN_DOCKER="20.10.0"   # docker is a daemon, not in .tool-versions — minimum only.

# --- Helpers.
err()  { printf '  ✗ %s\n' "$*" >&2; }
ok()   { printf '  ✓ %s\n' "$*"; }
warn() { printf '  ! %s\n' "$*" >&2; }

# Read a pinned version from .tool-versions (first match wins). Empty if absent.
pin() {
  awk -v k="$1" '$1==k {print $2; exit}' "${TOOL_VERSIONS_FILE}"
}

# Compare semver-ish version strings. Returns 0 if $1 >= $2.
version_ge() {
  printf '%s\n%s\n' "$2" "$1" | sort -V -C
}

# Exact-ish match: actual equals the pin, or is a patch under it (pin "1.22"
# matches "1.22.4"). Lets a "1.22" pin accept any 1.22.x without false-matching
# "1.220".
version_matches() {
  local actual="$1" want="$2"
  [[ "${actual}" == "${want}" || "${actual}" == "${want}".* ]]
}

# Extract the installed version of a tool (bare semver). "0.0.0" if it fails.
tool_version() {
  case "$1" in
    docker)  docker version --format '{{.Client.Version}}' | sed 's/-.*//' ;;
    k3d)     k3d version | awk '/^k3d version/ {sub(/^v/,"",$3); print $3}' ;;
    kubectl) kubectl version --client -o json 2>/dev/null | grep gitVersion | head -1 | sed 's/.*"v//; s/".*//' ;;
    helm)    helm version --short | sed 's/^v//; s/+.*//' ;;
    go)      go version | awk '{sub(/^go/,"",$3); print $3}' ;;
    tilt)    tilt version | sed 's/^v//; s/,.*//' ;;
    air)     air -v 2>&1 | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1 | sed 's/^v//' ;;
  esac
}

# Require a binary at >= a minimum version.
check_min() {
  local name="$1" min="$2"
  if ! command -v "${name}" >/dev/null 2>&1; then err "${name} not found in PATH"; return 1; fi
  local actual; actual="$(tool_version "${name}" 2>/dev/null || echo "0.0.0")"
  if version_ge "${actual:-0.0.0}" "${min}"; then ok "${name} ${actual} (>= ${min})"
  else err "${name} ${actual} is below minimum ${min} (.tool-versions). Upgrade it."; return 2; fi
}

# Require a binary at exactly the pinned version (patch-tolerant).
check_exact() {
  local name="$1" want="$2"
  if ! command -v "${name}" >/dev/null 2>&1; then err "${name} not found in PATH"; return 1; fi
  local actual; actual="$(tool_version "${name}" 2>/dev/null || echo "0.0.0")"
  if version_matches "${actual:-0.0.0}" "${want}"; then ok "${name} ${actual} (== ${want})"
  else err "${name} ${actual} does not match pinned ${want} (.tool-versions). Install the pinned version."; return 2; fi
}

# Like check_exact, but skip with a warning if the tool is absent (optional tool).
check_exact_optional() {
  local name="$1" want="$2"
  if ! command -v "${name}" >/dev/null 2>&1; then
    warn "${name} not installed — skipping (optional; for the Tilt inner loop, A19 — run 'make dev-tools')."
    return 0
  fi
  check_exact "${name}" "${want}"
}

if [[ ! -f "${TOOL_VERSIONS_FILE}" ]]; then
  err "${TOOL_VERSIONS_FILE} not found. It pins the tool versions this script enforces."
  exit 1
fi

printf '== Tool versions (pinned in local/.tool-versions) ==\n'
rc=0
check_min            docker  "${MIN_DOCKER}"  || rc=$?
check_exact          k3d     "$(pin k3d)"     || rc=$?
check_min            kubectl "$(pin kubectl)" || rc=$?
check_min            helm    "$(pin helm)"    || rc=$?
check_min            go      "$(pin go)"      || rc=$?
check_exact_optional tilt    "$(pin tilt)"    || rc=$?
check_exact_optional air     "$(pin air)"     || rc=$?

if (( rc != 0 )); then
  err "Tool version checks failed. Install/upgrade the failing tools to match .tool-versions and re-run."
  exit "${rc}"
fi

# --- Mode-specific assertions.
printf '\n== Runtime auth (RUNTIME_AUTH=%s) ==\n' "${RUNTIME_AUTH}"

case "${RUNTIME_AUTH}" in
  apikey)
    if [[ -z "${ANTHROPIC_API_KEY:-}" ]]; then
      err "ANTHROPIC_API_KEY is not set."
      err "Either set it in ${ENV_FILE} (or your shell) before cluster-up,"
      err "or switch to RUNTIME_AUTH=*** if you don't have an API key on hand."
      exit 3
    fi
    ok "ANTHROPIC_API_KEY is set (len=${#ANTHROPIC_API_KEY})"
    ;;

  host-mount)
    if [[ -z "${HOST_CLAUDE_DIR:-}" ]]; then
      err "HOST_CLAUDE_DIR is not set (required for RUNTIME_AUTH=*** )."
      err "Set HOST_CLAUDE_DIR=\${HOME}/.claude in ${ENV_FILE}."
      exit 3
    fi
    if [[ ! -d "${HOST_CLAUDE_DIR}" ]]; then
      err "HOST_CLAUDE_DIR=${HOST_CLAUDE_DIR} does not exist."
      err "Run 'claude login' on this host first (see aws-local-test-plan.md §3.3a)."
      exit 3
    fi
    ok "HOST_CLAUDE_DIR=${HOST_CLAUDE_DIR} exists"

    if ! command -v claude >/dev/null 2>&1; then
      err "claude CLI not found in PATH (required for RUNTIME_AUTH=*** preflight)."
      exit 3
    fi
    # Don't burn tokens or hang the script — bound the ping to 30s.
    if timeout 30 claude -p "ping" --output-format json --verbose >/dev/null 2>&1; then
      ok "claude -p ping succeeded against host session"
    else
      err "claude -p ping failed. Re-run 'claude login' on this host."
      exit 3
    fi
    ;;

  *)
    err "RUNTIME_AUTH=${RUNTIME_AUTH} is not recognized. Expected 'apikey' or 'host-mount'."
    exit 3
    ;;
esac

printf '\nAll prereqs OK.\n'
