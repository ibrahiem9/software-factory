# Static build of the orchestrator control plane (objective A15 build-images).
# Build context is the repo root (one go.mod):
#
#   docker build -f cmd/orchestrator/Dockerfile -t orchestrator:local .
#   k3d image import orchestrator:local -c agent-local
#
# Tag convention: orchestrator:local (matches local/manifests/platform/orchestrator.yaml).
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -o /orchestrator ./cmd/orchestrator

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /orchestrator /orchestrator
EXPOSE 8080
ENTRYPOINT ["/orchestrator"]
