# syntax=docker/dockerfile:1.10
# Multi-arch build for faber-controller (linux/amd64 and linux/arm64).
# Stage 1 compiles the embedded React/TypeScript Web GUI into internal/ui/dist.
# Stage 2 builds a static CGO_ENABLED=0 Go binary embedding internal/ui/dist.
# Stage 3 packages the binary on distroless nonroot (uid/gid 65532).

ARG NODE_VERSION=22
ARG GO_VERSION=1.27
ARG PNPM_VERSION=11.10.0
ARG VERSION=dev

FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS ui-builder

ARG PNPM_VERSION

WORKDIR /src/internal/ui/web

RUN corepack enable && corepack prepare "pnpm@${PNPM_VERSION}" --activate

COPY internal/ui/web/package.json internal/ui/web/pnpm-lock.yaml internal/ui/web/pnpm-workspace.yaml ./
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --store-dir=/root/.local/share/pnpm/store

COPY internal/ui/web/ ./
RUN pnpm run build

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS go-builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    go mod download

COPY api/ ./api/
COPY cmd/faber-controller/ ./cmd/faber-controller/
COPY internal/catalog/ ./internal/catalog/
COPY internal/connector/ ./internal/connector/
COPY internal/engine/ ./internal/engine/
COPY internal/operator/ ./internal/operator/
COPY internal/observability/ ./internal/observability/
COPY internal/store/ ./internal/store/
COPY internal/ui/*.go ./internal/ui/
COPY --from=ui-builder /src/internal/ui/dist ./internal/ui/dist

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

# 8080: HTTP JSON API, SSE stream, webhooks and embedded web GUI
# 8081: /healthz and /readyz probes
# 9090: Prometheus /metrics
EXPOSE 8080 8081 9090

ENTRYPOINT ["/faber-controller"]
