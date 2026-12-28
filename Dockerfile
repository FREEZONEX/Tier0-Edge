# Build for the local Linux architecture. Only public base images are needed.
ARG GO_IMAGE=golang:1.26.12-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe
ARG NODE_IMAGE=node:22.24.0-alpine3.25@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400
ARG NATS_IMAGE=nats:2.14.11@sha256:58d48332a141c3659b2fae4aa1497ef6723cd7f106c6fe66635e9f79f142d85d
ARG DB_IMAGE=timescale/timescaledb:2.32.3-pg17@sha256:5e9d87b4a007faff6d15c1c9cef8dfecdb7a178a5dcc5cc01aac942504c97764
ARG REVISION=local
ARG SITE_PROFILE=aws-prod
FROM ${NATS_IMAGE} AS nats
FROM ${NODE_IMAGE} AS node
FROM ${GO_IMAGE} AS binaries
WORKDIR /src
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/lib/libstdc++.so.6* /usr/lib/libgcc_s.so.1 /usr/lib/
COPY third_party/ third_party/
COPY backend/go.mod backend/go.sum backend/
ARG GOPROXY=https://proxy.golang.org
ENV GOTOOLCHAIN=local GOMAXPROCS=4 GOFLAGS=-mod=readonly
RUN --mount=type=cache,target=/go/pkg/mod cd backend && go mod download
COPY backend/ backend/
COPY deploy/.env.default deploy/
COPY scripts/deploy/ scripts/deploy/
ARG TARGETARCH
ARG REVISION
ARG SITE_PROFILE
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    TIER0_NATIVE_SITE_PROFILE="$SITE_PROFILE" sh scripts/deploy/build-linux-native-binaries.sh "$TARGETARCH" /bin-out "$REVISION"

# Node 22 ships npm 10. Keep npm's bundled tar on its supported 7.x line.
FROM scratch AS npm-archives
ADD --checksum=sha256:ee5fc68e724c4bdba38db9d96d9c661d4e736e4be7001ae44d2fbbaa52159514 https://registry.npmjs.org/npm/-/npm-11.21.3.tgz /npm.tgz
ADD --checksum=sha256:c6720e7bb10839d1bc01261741b12ec0e5f46d16f15f5e5691ce6bae561d85f6 https://registry.npmjs.org/tar/-/tar-7.5.24.tgz /tar.tgz

FROM node AS web
RUN --mount=type=bind,from=npm-archives,target=/archives \
    set -eu; root=/usr/local/lib/node_modules/npm; \
    rm -rf "$root"; mkdir -p "$root"; \
    tar -xzf /archives/npm.tgz --strip-components=1 -C "$root"; \
    rm -rf "$root/node_modules/tar"; mkdir -p "$root/node_modules/tar"; \
    tar -xzf /archives/tar.tgz --strip-components=1 -C "$root/node_modules/tar"; \
    npm --version && node -p "require('$root/node_modules/tar/package.json').version"
ARG TARGETARCH
COPY scripts/deploy/stage-native-app-tools.mjs /src/scripts/deploy/
WORKDIR /src/frontend
ENV TURBO_TELEMETRY_DISABLED=1
COPY frontend/ ./
COPY packages/app-data-client/ /src/packages/app-data-client/
RUN --mount=type=cache,target=/pnpm-store \
    npm install -g pnpm@10.34.10 --no-audit --no-fund && \
    node /src/scripts/deploy/stage-native-app-tools.mjs /tools "linux/$TARGETARCH" /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm && \
    pnpm install --store-dir=/pnpm-store --config.shamefully-hoist=true --ignore-scripts --frozen-lockfile && pnpm build:web

FROM node AS camera-ffmpeg
ARG TARGETARCH
RUN apk --no-cache add bash build-base curl xz nasm
COPY backend/camera-ffmpeg/build.sh /build-camera.sh
RUN --mount=type=cache,target=/var/cache/tier0-ffmpeg \
    bash /build-camera.sh "linux/$TARGETARCH" /out /var/cache/tier0-ffmpeg

FROM node AS mqtt
WORKDIR /mqtt
COPY runtime/mqtt-native/ ./
RUN npm ci --omit=dev --bin-links=false --no-audit --no-fund

FROM ${DB_IMAGE} AS edge
# The database image supplies the final Alpine filesystem. Require the fixed
# packages at build time, even when a mirror still serves an older index.
RUN apk add --no-cache --upgrade unixodbc \
    'busybox>=1.37.0-r35' 'busybox-binsh>=1.37.0-r35' 'ssl_client>=1.37.0-r35' \
    'krb5-libs>=1.22.4-r0' 'sqlite-libs>=3.54.1-r1'
# Edge starts as postgres through native-launcher. The upstream root entrypoint
# and its privilege helper, tuning CLI and bulk importer are not used.
RUN rm -f /usr/local/bin/gosu /usr/local/bin/timescaledb-tune /usr/local/bin/timescaledb-parallel-copy
ARG REVISION
ARG SITE_PROFILE
LABEL org.opencontainers.image.source="https://github.com/FREEZONEX/Tier0-Edge" \
      org.opencontainers.image.revision="${REVISION}" org.opencontainers.image.version="3.0.3" \
      com.tier0.edge.site-profile="${SITE_PROFILE}"
WORKDIR /opt/tier0
COPY --from=node /usr/local/bin/node node/node
COPY --from=web /tools/node/node_modules/ node/node_modules/
COPY --from=nats /nats-server nats/nats-server
COPY --from=mqtt /mqtt/ mqtt/
COPY --from=web /src/frontend/apps/web/dist/ web/
COPY --from=binaries /bin-out/native-launcher ./
COPY --from=binaries /bin-out/backend /bin-out/stream-executor /bin-out/source-runtime /bin-out/fleet-agent backend/
COPY --from=camera-ffmpeg /out/backend/ffmpeg backend/ffmpeg
COPY --from=camera-ffmpeg /out/licenses/ licenses/
COPY backend/etc/i18n/*.json backend/etc/i18n/
COPY backend/etc/backend.yaml backend/backend.template.yaml
COPY backend/http/swagger.json backend/http/
COPY --from=node /usr/local/LICENSE licenses/Node-LICENSE.txt
COPY LICENSE deploy/docker/NATS-LICENSE.txt licenses/
COPY third_party/go-msrpc/LICENSE licenses/go-msrpc-LICENSE.txt
COPY third_party/gopcua/opcua/LICENSE licenses/opcua-LICENSE.txt
COPY third_party/modbus/LICENSE.txt licenses/modbus-LICENSE.txt
COPY --chmod=755 deploy/docker/entrypoint.sh ./
# Git archive extraction and local checkouts may use a restrictive umask.
# Only the immutable application files need to be readable by postgres.
RUN --mount=type=bind,target=/src \
    chmod -R a+rX,go-w web mqtt node backend/etc backend/http backend/backend.template.yaml licenses && \
    ln -s /usr/local postgres && \
    TIER0_NATIVE_SITE_PROFILE="$SITE_PROFILE" node/node /src/deploy/docker/manifest.mjs "$REVISION"
USER postgres
EXPOSE 18080
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=10s --timeout=5s --start-period=120s --retries=6 \
    CMD wget -q -T 4 -O /dev/null http://127.0.0.1:18080/readyz || exit 1
ENTRYPOINT ["/opt/tier0/entrypoint.sh"]
CMD []
