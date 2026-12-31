# Minimal static build of the capture-shim webhook sink (objective A8).
# Built + `k3d image import`-ed by bootstrap-gitea.sh — no registry needed.
# Tag convention: capture-shim:local
FROM golang:1.24-alpine AS build
WORKDIR /src
# Module files first for layer caching. The shim only uses the stdlib, so this
# is just `go.mod`/`go.sum` — no module download needed, but keep it explicit.
COPY go.mod go.sum ./
COPY cmd/capture-shim ./cmd/capture-shim
RUN CGO_ENABLED=0 go build -o /capture-shim ./cmd/capture-shim

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /capture-shim /capture-shim
EXPOSE 9000
ENTRYPOINT ["/capture-shim"]
