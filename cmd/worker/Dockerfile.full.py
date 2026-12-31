# Python worker image for LOCAL_PROFILE=full — the real-Claude runtime path for
# a PYTHON project (objective B8c). It is the per-project counterpart of
# Dockerfile.full (which carries the Go toolchain): same worker binary + Node +
# the Claude Code CLI, but with Python 3 + a pre-provisioned virtualenv + pytest
# instead of the Go toolchain.
#
# Selection is per project, not global: a projects row sets worker_image to this
# image's tag (worker-full-py:local) and check_commands to the project's checks
# (e.g. "pip install -e . ; pytest -q"); the dispatcher renders both into that
# project's worker Job (internal/dispatcher Renderer, B8c). Go projects keep
# worker-full:local.
#
# Tag convention: worker-full-py:local.
#
#   docker build -f cmd/worker/Dockerfile.full.py -t worker-full-py:local .
#   k3d image import worker-full-py:local -c agent-local
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY prompts ./prompts
RUN CGO_ENABLED=0 go build -o /out/worker ./cmd/worker

# Final image: Python 3 + Node + the Claude Code CLI + git/bash. No Go toolchain —
# this image is for Python projects whose checks are pytest, not `go test`.
FROM python:3.12-bookworm
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git bash \
 && curl -fsSL https://deb.nodesource.com/setup_20.x | bash - \
 && apt-get install -y --no-install-recommends nodejs \
 && npm install -g @anthropic-ai/claude-code \
 && npm cache clean --force \
 && apt-get purge -y curl && apt-get autoremove -y \
 && apt-get clean && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/worker /usr/local/bin/worker

# Non-root runtime (the worker Job sets runAsUser=WORKER_RUN_AS_UID, default
# 1000). A pre-provisioned virtualenv on PATH gives uid 1000 a writable site so
# the project's `pip install -e .` / `pytest` (its CHECK_COMMANDS) work without
# root and without tripping Debian's PEP-668 externally-managed guard. pytest is
# baked in so a project that only declares it as a dev-dep still has the runner.
ENV HOME=/home/runner \
    VIRTUAL_ENV=/home/runner/venv \
    PATH=/home/runner/venv/bin:$PATH \
    PIP_DISABLE_PIP_VERSION_CHECK=1
RUN useradd -m -u 1000 runner \
 && python3 -m venv "$VIRTUAL_ENV" \
 && "$VIRTUAL_ENV/bin/pip" install --no-cache-dir --upgrade pip pytest \
 && chown -R 1000:1000 /home/runner
ENTRYPOINT ["/usr/local/bin/worker"]
