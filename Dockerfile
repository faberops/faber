# syntax=docker/dockerfile:1.10
# Multi-arch build for faber-controller (linux/amd64 and linux/arm64).
# Stage 1 builds a static CGO_ENABLED=0 Go binary. The Proba console ships
# separately as ghcr.io/faberops/proba from ui/Dockerfile.
# Stage 2 packages the binary on distroless nonroot (uid/gid 65532).

ARG GO_VERSION=1.27
ARG VERSION=dev

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS go-builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    go mod download

COPY api/ ./api/
COPY cmd/faber-controller/ ./cmd/faber-controller/
COPY config/crd/ ./config/crd/
COPY internal/catalog/ ./internal/catalog/
COPY internal/connector/ ./internal/connector/
COPY internal/engine/ ./internal/engine/
COPY internal/operator/ ./internal/operator/
COPY internal/observability/ ./internal/observability/
COPY internal/store/ ./internal/store/
COPY internal/ui/*.go ./internal/ui/
COPY internal/upgrades/ ./internal/upgrades/

ARG TARGETOS
ARG TARGETARCH
ARG VERSION

RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/faber-controller \
    ./cmd/faber-controller

FROM gcr.io/distroless/static-debian12:nonroot

USER 65532:65532

COPY --from=go-builder /out/faber-controller /faber-controller

# 8080: HTTP JSON API, SSE stream and webhooks
# 8081: /healthz and /readyz probes
# 9090: Prometheus /metrics
EXPOSE 8080 8081 9090

ENTRYPOINT ["/faber-controller"]
