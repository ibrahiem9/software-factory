#!/usr/bin/env bash
# install-tools.sh — install the pinned OPTIONAL dev tools for the Tilt inner
# loop (objective A19): tilt + air. Lets anyone clone the repo and get the
# hot-reload loop working on any host with `make dev-tools`.
#
# Idempotent: a tool already at its pin is skipped. Pins are read from
# local/.tool-versions (single source of truth — bump there, not here).
#
#   tilt -> versioned release tarball from GitHub into INSTALL_DIR
#           (default /usr/local/bin; sudo used only if it isn't writable).
#   air  -> `go install github.com/air-verse/air@v<pin>` into $(go env GOPATH)/bin.
#
# The smoke/full/soak paths and CI do NOT need these — check-prereqs treats both
# as optional. This script is only for developers who want the inner loop.
#
# Usage: ./local/scripts/install-tools.sh    (or: make dev-tools)
#   INSTALL_DIR=$HOME/.local/bin ./local/scripts/install-tools.sh   # no sudo

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TOOL_VERSIONS="${REPO_ROOT}/local/.tool-versions"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"

[[ -f "${TOOL_VERSIONS}" ]] || { echo "ERROR: ${TOOL_VERSIONS} not found" >&2; exit 1; }

pin()  { awk -v k="$1" '$1==k {print $2; exit}' "${TOOL_VERSIONS}"; }
have() { command -v "$1" >/dev/null 2>&1; }
# Write into INSTALL_DIR directly if we can, else escalate with sudo.
as_root() { if [[ -w "${INSTALL_DIR}" ]]; then "$@"; else sudo "$@"; fi; }

TILT_PIN="$(pin tilt)"
AIR_PIN="$(pin air)"

install_tilt() {
  if have tilt && [[ "$(tilt version 2>/dev/null | sed 's/^v//; s/,.*//')" == "${TILT_PIN}" ]]; then
    echo "✓ tilt ${TILT_PIN} already installed ($(command -v tilt))"; return
  fi
  local os arch
  case "$(uname -s)" in
    Linux)  os=linux ;;
    Darwin) os=mac ;;
    *) echo "ERROR: unsupported OS $(uname -s) for tilt install" >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64)   arch=x86_64 ;;
    aarch64|arm64)  arch=arm64 ;;
    *) echo "ERROR: unsupported arch $(uname -m) for tilt install" >&2; exit 1 ;;
  esac
  local tarball="tilt.${TILT_PIN}.${os}.${arch}.tar.gz"
  local url="https://github.com/tilt-dev/tilt/releases/download/v${TILT_PIN}/${tarball}"
  echo "Installing tilt ${TILT_PIN} (${os}/${arch}) -> ${INSTALL_DIR}"
  local tmp; tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp}"' RETURN
  curl -fsSL "${url}" -o "${tmp}/${tarball}"
  tar -xzf "${tmp}/${tarball}" -C "${tmp}" tilt
  as_root install -d "${INSTALL_DIR}"
  as_root install -m 0755 "${tmp}/tilt" "${INSTALL_DIR}/tilt"
  echo "✓ tilt -> ${INSTALL_DIR}/tilt"
}

install_air() {
  have go || { echo "ERROR: go is required to install air" >&2; exit 1; }
  local gobin; gobin="$(go env GOBIN)"; [[ -n "${gobin}" ]] || gobin="$(go env GOPATH)/bin"
  # Match the exact pinned version, not a prefix; [^0-9] terminator is portable
  # (BSD/macOS grep lacks GNU's \b word boundary).
  if have air && air -v 2>&1 | grep -qE "v${AIR_PIN}([^0-9]|$)"; then
    echo "✓ air ${AIR_PIN} already installed ($(command -v air))"; return
  fi
  echo "Installing air ${AIR_PIN} via go install -> ${gobin}"
  # Empty GOFLAGS for this one command so a repo-level -mod=vendor / build flag
  # can't break installing an external module.
  env GOFLAGS='' go install "github.com/air-verse/air@v${AIR_PIN}"
  echo "✓ air -> ${gobin}/air"
  case ":${PATH}:" in
    *":${gobin}:"*) ;;
    *) echo "  ! ${gobin} is not on PATH — add it so 'air' (and the dev image build) resolve it" >&2 ;;
  esac
}

install_tilt
install_air
echo
echo "Dev tools ready. Next: make cluster-up && make deploy && make tilt"
