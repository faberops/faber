# syntax=docker/dockerfile:1.10
# Multi-arch offline validator sandbox image for faber Tier 1 gVisor pods.
# Bundles sandboxd (agent-sandbox v1.0.12), git, flate, helm, kustomize, kubeconform and yq.
# Runs strictly as non-root uid/gid 1000 with zero credentials and zero network egress.

ARG GO_VERSION=1.27
ARG AGENT_SANDBOX_VERSION=v1.0.12
ARG FLATE_VERSION=v0.8.0
ARG HELM_VERSION=v3.17.3
ARG KUSTOMIZE_VERSION=v5.6.0
ARG KUBECONFORM_VERSION=v0.7.0
ARG YQ_VERSION=v4.45.4

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS builder

ARG TARGETOS
ARG TARGETARCH
ARG AGENT_SANDBOX_VERSION
ARG FLATE_VERSION
ARG HELM_VERSION
ARG KUSTOMIZE_VERSION
ARG KUBECONFORM_VERSION
ARG YQ_VERSION

ENV CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH}

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    git \
    tar \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src
RUN mkdir -p /out

# 1. Build sandboxd from kubernetes-sigs/agent-sandbox v1.0.12.
RUN git clone --depth 1 --branch "${AGENT_SANDBOX_VERSION}" \
      https://github.com/kubernetes-sigs/agent-sandbox.git /src/agent-sandbox \
    && cd /src/agent-sandbox/packages/sandboxd \
    && go build -trimpath -ldflags="-s -w" -o /out/sandboxd ./cmd/sandboxd

# 2. Build flate, kustomize, kubeconform and yq as static Go binaries.
# Go forbids GOBIN during cross-compilation, so install into GOPATH and copy out.
RUN GOPATH=/tmp/go-tools GOBIN= go install -trimpath -ldflags="-s -w" \
      "github.com/home-operations/flate/cmd/flate@${FLATE_VERSION}" \
    && GOPATH=/tmp/go-tools GOBIN= go install -trimpath -ldflags="-s -w" \
      "sigs.k8s.io/kustomize/kustomize/v5@${KUSTOMIZE_VERSION}" \
    && GOPATH=/tmp/go-tools GOBIN= go install -trimpath -ldflags="-s -w" \
      "github.com/yannh/kubeconform/cmd/kubeconform@${KUBECONFORM_VERSION}" \
    && GOPATH=/tmp/go-tools GOBIN= go install -trimpath -ldflags="-s -w" \
      "github.com/mikefarah/yq/v4@${YQ_VERSION}" \
    && if [ -d "/tmp/go-tools/bin/${TARGETOS}_${TARGETARCH}" ]; then \
         cp /tmp/go-tools/bin/"${TARGETOS}_${TARGETARCH}"/* /out/; \
       else \
         cp /tmp/go-tools/bin/* /out/; \
       fi \
    && rm -rf /tmp/go-tools

# 4. Fetch official multi-arch helm binary for TARGETOS/TARGETARCH.
RUN curl -fsSL "https://get.helm.sh/helm-${HELM_VERSION}-${TARGETOS}-${TARGETARCH}.tar.gz" \
    | tar -xz --strip-components=1 -C /out "${TARGETOS}-${TARGETARCH}/helm" \
    && chmod 0755 /out/sandboxd /out/flate /out/kustomize /out/kubeconform /out/yq /out/helm

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    git \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 faber \
    && useradd --uid 1000 --gid 1000 --home-dir /home/faber --create-home --shell /bin/sh faber \
    && mkdir -p /workspace \
    && chown -R 1000:1000 /workspace /home/faber

COPY --from=builder /out/sandboxd /usr/local/bin/sandboxd
COPY --from=builder /out/flate /usr/local/bin/flate
COPY --from=builder /out/helm /usr/local/bin/helm
COPY --from=builder /out/kustomize /usr/local/bin/kustomize
COPY --from=builder /out/kubeconform /usr/local/bin/kubeconform
COPY --from=builder /out/yq /usr/local/bin/yq

USER 1000:1000
WORKDIR /workspace

ENV HOME=/home/faber \
    GIT_TERMINAL_PROMPT=0 \
    GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0=safe.directory \
    GIT_CONFIG_VALUE_0=/workspace \
    HELM_CACHE_HOME=/tmp/helm-cache \
    HELM_CONFIG_HOME=/tmp/helm-config \
    HELM_DATA_HOME=/tmp/helm-data

EXPOSE 8080 9090

ENTRYPOINT ["/usr/local/bin/sandboxd"]
