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
RUN --mount=type=cache,id=enterprise-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=enterprise-source-runtime-build-${TARGETOS}-${TARGETARCH},target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOMAXPROCS=2 \
    go build -p=2 -buildvcs=false -trimpath -ldflags='-s -w' -o /out/source-runtime ./cmd/source-runtime
RUN mkdir -p /out/run/source-runtime /out/source-opcua-pki \
    && chmod 0750 /out/run/source-runtime && chmod 0700 /out/source-opcua-pki

# One runtime image for every protocol adapter. No shell, package manager or
# TLS store; the static binary serves its private socket directly. Directories
# are owned by uid 1000 so the persistent certificate volume written by the
# previous Node container (uid 1000) stays readable across the upgrade.
FROM scratch
COPY --from=builder --chown=1000:1000 /out/run /run
COPY --from=builder --chown=1000:1000 /out/source-opcua-pki /var/lib/source-opcua/pki
COPY --from=builder --chmod=0755 /out/source-runtime /app/source-runtime
USER 1000:1000
ENV GOMEMLIMIT=512MiB GOMAXPROCS=2
ENTRYPOINT ["/app/source-runtime"]
