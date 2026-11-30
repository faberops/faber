# syntax=docker/dockerfile:1.10
# Minimal deterministic OpenAI-compatible mock LLM server for kind release E2E tests.

ARG GO_VERSION=1.27

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src

COPY main.go ./

RUN go mod init faber-mockllm && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/mockllm ./main.go

FROM gcr.io/distroless/static-debian12:nonroot

USER 65532:65532

COPY --from=builder /out/mockllm /mockllm

EXPOSE 8080

ENTRYPOINT ["/mockllm"]
