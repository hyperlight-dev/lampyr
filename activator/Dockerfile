FROM golang:1.26-bookworm AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN for attempt in 1 2 3; do \
      status=0; \
      GOENV=off GOPRIVATE= GONOPROXY= GONOSUMDB= \
        GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org GOWORK=off \
        go mod download all || status=$?; \
      [ "$status" -eq 0 ] && exit 0; \
      [ "$attempt" -eq 3 ] || sleep "$attempt"; \
    done; \
    exit "$status"
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY k8s/dashboard.go k8s/observability-dashboard.json ./k8s/
RUN CGO_ENABLED=0 go build -o /out/fiber-router ./cmd/fiber-router

FROM ubuntu:24.04
COPY --from=build /out/fiber-router /usr/local/bin/fiber-router
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/fiber-router"]
