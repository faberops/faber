# syntax=docker/dockerfile:1.10
# Multi-arch zero-egress IaC validator sandbox image for Faber Tier 1 gVisor pods.
# Bundles sandboxd (agent-sandbox v1.0.12), pinned OpenTofu (tofu), pinned tflint and git.
# Runs strictly as non-root uid/gid 65532 with read-only rootfs support, zero credentials and zero network egress.

ARG GO_VERSION=1.27
ARG AGENT_SANDBOX_VERSION=v1.0.12
ARG OPENTOFU_VERSION=v1.13.11
ARG TFLINT_VERSION=v0.66.0

# Stage 1: Shared Go cross-compilation base (runs once for amd64+arm64).
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS go-base

RUN rm -f /etc/apt/apt.conf.d/docker-clean \
    && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

RUN --mount=type=cache,id=apt-cache-gobase-iac,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lib-gobase-iac,target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      tar \
      unzip

ENV CGO_ENABLED=0 \
    GOMODCACHE=/go/pkg/mod

WORKDIR /src

# Stage 2: Build sandboxd from kubernetes-sigs/agent-sandbox.
FROM go-base AS sandboxd-builder

ARG AGENT_SANDBOX_VERSION

RUN git clone --depth 1 --branch "${AGENT_SANDBOX_VERSION}" \
      https://github.com/kubernetes-sigs/agent-sandbox.git /src/agent-sandbox

WORKDIR /src/agent-sandbox/packages/sandboxd

ARG TARGETOS
ARG TARGETARCH

RUN --mount=type=cache,id=gomod-sandbox-iac,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild-sandbox-iac-${TARGETARCH},target=/root/.cache/go-build \
    mkdir -p /out \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
       go build -trimpath -ldflags="-s -w" -o /out/sandboxd ./cmd/sandboxd \
    && chmod 0755 /out/sandboxd

# Stage 3: Fetch official pinned multi-arch OpenTofu and tflint binaries.
FROM go-base AS iac-tools-fetcher

ARG TARGETARCH
ARG OPENTOFU_VERSION
ARG TFLINT_VERSION

RUN mkdir -p /out \
    && case "${TARGETARCH}" in \
         amd64|arm64) ;; \
         *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
       esac \
    && curl -fsSL "https://github.com/opentofu/opentofu/releases/download/${OPENTOFU_VERSION}/tofu_${OPENTOFU_VERSION#v}_linux_${TARGETARCH}.tar.gz" \
       | tar -xz -C /out tofu \
    && curl -fsSL "https://github.com/terraform-linters/tflint/releases/download/${TFLINT_VERSION}/tflint_linux_${TARGETARCH}.zip" \
       -o /tmp/tflint.zip \
    && unzip -q -o /tmp/tflint.zip tflint -d /out \
    && rm -f /tmp/tflint.zip \
    && chmod 0755 /out/tofu /out/tflint

# Final stage: minimal non-root zero-egress IaC validator runtime.
FROM debian:bookworm-slim

ARG TARGETARCH

RUN rm -f /etc/apt/apt.conf.d/docker-clean \
    && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

RUN --mount=type=cache,id=apt-cache-iac-${TARGETARCH},target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lib-iac-${TARGETARCH},target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      git \
    && git config --system safe.directory /workspace \
    && groupadd --gid 65532 faber \
    && useradd --uid 65532 --gid 65532 --home-dir /home/faber --create-home --shell /bin/sh faber \
    && mkdir -p /workspace \
    && chown -R 65532:65532 /workspace /home/faber

COPY --from=sandboxd-builder /out/sandboxd /usr/local/bin/sandboxd
COPY --from=iac-tools-fetcher /out/tofu /usr/local/bin/tofu
COPY --from=iac-tools-fetcher /out/tflint /usr/local/bin/tflint

USER 65532:65532
WORKDIR /workspace

ENV HOME=/tmp \
    GIT_TERMINAL_PROMPT=0 \
    TF_IN_AUTOMATION=1 \
    CHECKPOINT_DISABLE=1 \
    TFLINT_PLUGIN_DIR=/tmp/tflint-plugins \
    XDG_CACHE_HOME=/tmp/cache \
    XDG_CONFIG_HOME=/tmp/config \
    XDG_DATA_HOME=/tmp/data

EXPOSE 8080 9090

ENTRYPOINT ["/usr/local/bin/sandboxd"]
