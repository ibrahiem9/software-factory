# Build with the software-factory repository as context.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/local-loop-controller ./cmd/local-loop-controller
COPY internal ./internal
COPY prompts ./prompts
RUN CGO_ENABLED=0 go build -trimpath -o /controller ./cmd/local-loop-controller

FROM scratch
COPY --from=build /controller /controller
COPY local/migrations /migrations
COPY examples/local-loop/job.yaml /example/job.yaml
USER 10001:10001
ENTRYPOINT ["/controller"]
