# syntax=docker/dockerfile:1.10
# Multi-arch zero-egress security and compliance validator sandbox image for Faber Tier 1 gVisor pods.
# Bundles sandboxd (agent-sandbox v1.0.12), offline trivy (config/misconfig mode), kyverno CLI, pluto,
# offline kubeconform with pinned Kubernetes and GitOps CRD schemas, yq and git.
# Runs strictly as non-root uid/gid 65532 with read-only rootfs support, zero credentials and zero network egress.

ARG GO_VERSION=1.27
ARG AGENT_SANDBOX_VERSION=v1.0.12
ARG TRIVY_VERSION=v0.76.2
ARG KYVERNO_VERSION=v1.20.0
ARG PLUTO_VERSION=v5.24.6
ARG KUBECONFORM_VERSION=v0.7.0
ARG K8S_SCHEMA_VERSION=v1.34.12
ARG YQ_VERSION=v4.45.4

# Stage 1: Arch-independent offline Kubernetes and GitOps CRD schemas (runs once for amd64+arm64).
FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS schemas

RUN rm -f /etc/apt/apt.conf.d/docker-clean \
    && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

RUN --mount=type=cache,id=apt-cache-schemas-security,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lib-schemas-security,target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git

ARG K8S_SCHEMA_VERSION

RUN mkdir -p /out/schemas/k8s \
    && git clone --depth 1 --filter=blob:none --sparse \
         https://github.com/yannh/kubernetes-json-schema.git /src/k8s-schemas \
    && git -C /src/k8s-schemas sparse-checkout set "${K8S_SCHEMA_VERSION}-standalone-strict" \
    && cp /src/k8s-schemas/"${K8S_SCHEMA_VERSION}-standalone-strict"/*.json /out/schemas/k8s/ \
    && rm -rf /src/k8s-schemas

RUN for rel in \
      observability.giantswarm.io/silence_v1alpha2.json \
      helm.toolkit.fluxcd.io/helmrelease_v2.json \
      kustomize.toolkit.fluxcd.io/kustomization_v1.json \
      source.toolkit.fluxcd.io/gitrepository_v1.json \
      source.toolkit.fluxcd.io/ocirepository_v1.json \
      external-secrets.io/externalsecret_v1.json \
      gateway.networking.k8s.io/httproute_v1.json \
      monitoring.coreos.com/servicemonitor_v1.json; do \
      mkdir -p "/out/schemas/$(dirname "$rel")"; \
      curl -fsSL "https://k8s-schemas.home-operations.com/${rel}" -o "/out/schemas/${rel}"; \
    done

# Stage 2: Shared Go cross-compilation base (runs once for amd64+arm64).
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS go-base

RUN rm -f /etc/apt/apt.conf.d/docker-clean \
    && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

RUN --mount=type=cache,id=apt-cache-gobase-security,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lib-gobase-security,target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      tar

ENV CGO_ENABLED=0 \
    GOMODCACHE=/go/pkg/mod

WORKDIR /src

# Stage 3: Build sandboxd from kubernetes-sigs/agent-sandbox.
FROM go-base AS sandboxd-builder

ARG AGENT_SANDBOX_VERSION

RUN git clone --depth 1 --branch "${AGENT_SANDBOX_VERSION}" \
      https://github.com/kubernetes-sigs/agent-sandbox.git /src/agent-sandbox

WORKDIR /src/agent-sandbox/packages/sandboxd

ARG TARGETOS
ARG TARGETARCH

RUN --mount=type=cache,id=gomod-sandbox-security,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild-sandbox-security-${TARGETARCH},target=/root/.cache/go-build \
    mkdir -p /out \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
       go build -trimpath -ldflags="-s -w" -o /out/sandboxd ./cmd/sandboxd \
    && chmod 0755 /out/sandboxd

# Stage 4: Build kubeconform and yq as static Go binaries.
# Go forbids GOBIN during cross-compilation, so install into GOPATH and copy out.
FROM go-base AS tools-builder

ARG TARGETOS
ARG TARGETARCH

RUN mkdir -p /out

ARG KUBECONFORM_VERSION
RUN --mount=type=cache,id=gomod-sandbox-security,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild-sandbox-security-${TARGETARCH},target=/root/.cache/go-build \
    GOPATH=/tmp/go-tools GOBIN= GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go install -trimpath -ldflags="-s -w" \
      "github.com/yannh/kubeconform/cmd/kubeconform@${KUBECONFORM_VERSION}" \
    && if [ -d "/tmp/go-tools/bin/${TARGETOS}_${TARGETARCH}" ]; then \
         cp "/tmp/go-tools/bin/${TARGETOS}_${TARGETARCH}/kubeconform" /out/kubeconform; \
       else \
         cp /tmp/go-tools/bin/kubeconform /out/kubeconform; \
       fi \
    && chmod 0755 /out/kubeconform \
    && rm -rf /tmp/go-tools

ARG YQ_VERSION
RUN --mount=type=cache,id=gomod-sandbox-security,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild-sandbox-security-${TARGETARCH},target=/root/.cache/go-build \
    GOPATH=/tmp/go-tools GOBIN= GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go install -trimpath -ldflags="-s -w" \
      "github.com/mikefarah/yq/v4@${YQ_VERSION}" \
    && if [ -d "/tmp/go-tools/bin/${TARGETOS}_${TARGETARCH}" ]; then \
         cp "/tmp/go-tools/bin/${TARGETOS}_${TARGETARCH}/yq" /out/yq; \
       else \
         cp /tmp/go-tools/bin/yq /out/yq; \
       fi \
    && chmod 0755 /out/yq \
    && rm -rf /tmp/go-tools

# Stage 5: Fetch official pinned multi-arch trivy, kyverno CLI and pluto binaries.
FROM go-base AS security-tools-fetcher

ARG TARGETARCH
ARG TRIVY_VERSION
ARG KYVERNO_VERSION
ARG PLUTO_VERSION

RUN mkdir -p /out \
    && case "${TARGETARCH}" in \
         amd64) TRIVY_ARCH="64bit"; KYVERNO_ARCH="x86_64" ;; \
         arm64) TRIVY_ARCH="ARM64"; KYVERNO_ARCH="arm64" ;; \
         *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
       esac \
    && curl -fsSL "https://github.com/aquasecurity/trivy/releases/download/${TRIVY_VERSION}/trivy_${TRIVY_VERSION#v}_Linux-${TRIVY_ARCH}.tar.gz" \
       | tar -xz -C /out trivy \
    && curl -fsSL "https://github.com/kyverno/kyverno/releases/download/${KYVERNO_VERSION}/kyverno-cli_${KYVERNO_VERSION}_linux_${KYVERNO_ARCH}.tar.gz" \
       | tar -xz -C /out kyverno \
    && curl -fsSL "https://github.com/FairwindsOps/pluto/releases/download/${PLUTO_VERSION}/pluto_${PLUTO_VERSION#v}_linux_${TARGETARCH}.tar.gz" \
       | tar -xz -C /out pluto \
    && chmod 0755 /out/trivy /out/kyverno /out/pluto

# Final stage: minimal non-root zero-egress security validator runtime.
FROM debian:bookworm-slim

ARG TARGETARCH

RUN rm -f /etc/apt/apt.conf.d/docker-clean \
    && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

RUN --mount=type=cache,id=apt-cache-security-${TARGETARCH},target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lib-security-${TARGETARCH},target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      git \
    && git config --system safe.directory /workspace \
    && groupadd --gid 65532 faber \
    && useradd --uid 65532 --gid 65532 --home-dir /home/faber --create-home --shell /bin/sh faber \
    && mkdir -p /workspace /usr/local/libexec /usr/local/share/kubeconform-schemas \
    && chown -R 65532:65532 /workspace /home/faber

COPY --from=sandboxd-builder /out/sandboxd /usr/local/bin/sandboxd
COPY --from=security-tools-fetcher /out/trivy /usr/local/bin/trivy
COPY --from=security-tools-fetcher /out/kyverno /usr/local/bin/kyverno
COPY --from=security-tools-fetcher /out/pluto /usr/local/bin/pluto
COPY --from=tools-builder /out/yq /usr/local/bin/yq
COPY --from=tools-builder /out/kubeconform /usr/local/libexec/kubeconform
COPY --from=schemas /out/schemas /usr/local/share/kubeconform-schemas
COPY --chmod=0755 kubeconform-offline.sh /usr/local/bin/kubeconform

USER 65532:65532
WORKDIR /workspace

ENV HOME=/tmp \
    GIT_TERMINAL_PROMPT=0 \
    TRIVY_CACHE_DIR=/tmp/trivy-cache \
    TRIVY_SKIP_CHECK_UPDATE=true \
    TRIVY_SKIP_VERSION_CHECK=true \
    TRIVY_DISABLE_TELEMETRY=true \
    XDG_CACHE_HOME=/tmp/cache \
    XDG_CONFIG_HOME=/tmp/config \
    XDG_DATA_HOME=/tmp/data

EXPOSE 8080 9090

ENTRYPOINT ["/usr/local/bin/sandboxd"]
