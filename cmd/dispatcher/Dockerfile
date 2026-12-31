# Static build of the dispatcher (objective A15 build-images). Leases queued
# jobs and creates one worker Job each via client-go. Build context is the repo
# root (one go.mod):
#
#   docker build -f cmd/dispatcher/Dockerfile -t dispatcher:local .
#   k3d image import dispatcher:local -c agent-local
#
# Tag convention: dispatcher:local (matches local/manifests/platform/dispatcher.yaml).
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY prompts ./prompts
RUN CGO_ENABLED=0 go build -o /dispatcher ./cmd/dispatcher

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /dispatcher /dispatcher
ENTRYPOINT ["/dispatcher"]
