# Static build of the fake-Slack ApprovalChannel substitute (objective A14).
# Build context is the repo root (one go.mod), e.g. from the repo root:
#
#   docker build -f local/fake-slack/Dockerfile -t fake-slack:local .
#   k3d image import fake-slack:local -c agent-local
#
# Tag convention: fake-slack:local. Imported into k3d by the bootstrap scripts;
# no registry needed (mirrors cmd/capture-shim/Dockerfile).
FROM golang:1.24-alpine AS build
WORKDIR /src
# Module files first for layer caching.
COPY go.mod go.sum ./
RUN go mod download
# The service depends on internal/fakeslack + internal/slacksig, so the build
# needs the package tree, not just cmd/.
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -o /fake-slack ./cmd/fake-slack

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /fake-slack /fake-slack
EXPOSE 13000
ENTRYPOINT ["/fake-slack"]
