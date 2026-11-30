# syntax=docker/dockerfile:1.10
# Minimal deterministic OpenAI-compatible mock LLM server for kind release E2E tests.

ARG GO_VERSION=1.27

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS builder

WORKDIR /src

RUN go mod init faber-mockllm

COPY main.go ./

ARG TARGETOS
ARG TARGETARCH

RUN --mount=type=cache,id=gobuild-mockllm,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/mockllm ./main.go

FROM gcr.io/distroless/static-debian12:nonroot

USER 65532:65532

COPY --from=builder /out/mockllm /mockllm

EXPOSE 8080

ENTRYPOINT ["/mockllm"]
