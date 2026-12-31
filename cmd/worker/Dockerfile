# Static build of the worker phase-runner (objective A15 build-images).
#
# The worker shells `claude` (full profile) or `claude-stub` (smoke profile) per
# RUNTIME_ADAPTER, resolving the stub via PATH (internal/worker defaults
# opts.StubBin to "claude-stub"). So the image bundles BOTH the worker binary
# and the claude-stub binary on PATH, plus the run fixtures at the
# STUB_FIXTURE_DIR the worker template sets (/etc/claude-stub/fixtures). The
# worker uses go-git in-process for the clone (worker.EnsureCheckout at startup)
# and the commit/push, so no git binary is needed in this image.
#
# Build context is the repo root (one go.mod):
#
#   docker build -f cmd/worker/Dockerfile -t worker:local .
#   k3d image import worker:local -c agent-local
#
# Tag convention: worker:local (the dispatcher's WORKER_IMAGE for smoke).
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY prompts ./prompts
RUN CGO_ENABLED=0 go build -o /out/worker ./cmd/worker \
 && CGO_ENABLED=0 go build -o /out/claude-stub ./cmd/claude-stub

FROM gcr.io/distroless/static-debian12:nonroot
# Explicit PATH so the worker's exec.LookPath("claude-stub") resolves under
# distroless (which ships no profile to set one).
ENV PATH="/usr/local/bin"
COPY --from=build /out/worker /usr/local/bin/worker
COPY --from=build /out/claude-stub /usr/local/bin/claude-stub
# Baked run fixtures the stub replays (run/<outcome>.jsonl). The worker template
# points STUB_FIXTURE_DIR here.
COPY local/fixtures/run /etc/claude-stub/fixtures/run
ENTRYPOINT ["/usr/local/bin/worker"]
