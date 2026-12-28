# Build from the repository root; this image contains no Backend or scripts.
ARG GO_BUILD_IMAGE=golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe
FROM --platform=$BUILDPLATFORM ${GO_BUILD_IMAGE} AS builder
WORKDIR /src/backend
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
# backend/go.mod replaces gopcua to ../third_party/gopcua/opcua, so the copied
# tree must sit one level above the module root before the module graph loads.
COPY third_party /src/third_party
COPY backend/go.mod backend/go.sum ./
RUN --mount=type=cache,id=enterprise-go-mod,target=/go/pkg/mod go mod download
COPY backend/internal ./internal
COPY backend/share ./share
COPY backend/cmd/source-runtime ./cmd/source-runtime
# purego uses the system loader even with CGO disabled. Select the target's
# glibc interpreter explicitly so a native Alpine build cannot select musl.
RUN --mount=type=cache,id=enterprise-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=enterprise-source-runtime-build-${TARGETOS}-${TARGETARCH},target=/root/.cache/go-build \
    case "${TARGETARCH}" in \
      amd64) loader=/lib64/ld-linux-x86-64.so.2 ;; \
      arm64) loader=/lib/ld-linux-aarch64.so.1 ;; \
      *) exit 1 ;; \
    esac && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOMAXPROCS=2 \
    go build -p=2 -buildvcs=false -trimpath -ldflags="-s -w -I ${loader}" -o /out/source-runtime ./cmd/source-runtime
RUN mkdir -p /out/run/source-runtime /out/source-opcua-pki \
    && chmod 0750 /out/run/source-runtime && chmod 0700 /out/source-opcua-pki

# The driver manager is shared. Sites supply matching vendor drivers and DSNs.
FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates libodbc2 odbcinst && rm -rf /var/lib/apt/lists/*
# Keep UID 1000 so the previous OPC UA container's certificate volume stays readable.
COPY --from=builder --chown=1000:1000 /out/run /run
COPY --from=builder --chown=1000:1000 /out/source-opcua-pki /var/lib/source-opcua/pki
COPY --from=builder --chmod=0755 /out/source-runtime /app/source-runtime
USER 1000:1000
ENV GOMEMLIMIT=512MiB GOMAXPROCS=2
ENTRYPOINT ["/app/source-runtime"]
