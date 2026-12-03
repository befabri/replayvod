# syntax=docker/dockerfile:1.7

# Generate the tRPC + Zod TypeScript client the dashboard imports. These files
# are gitignored (regeneratable from the Go tRPC procedures), so the build must
# produce them rather than rely on a checked-in copy. Architecture-independent,
# so it runs once on the native build platform.
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine3.23@sha256:23f198931d4bd83b4f5a613bd75656257ae8bf832dcbc2db80e1050b5219ca2a AS gen

WORKDIR /src
COPY server/go.mod server/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY server/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /gen && \
    go tool trpcgo generate -o /gen/trpc.ts --zod /gen/zod.ts --enums /gen/enums.ts ./...

# The dashboard compiles to architecture-independent static assets, so build it
# once on the native build platform regardless of the target arch.
FROM --platform=$BUILDPLATFORM node:24-alpine AS dashboard-builder

WORKDIR /dashboard
COPY dashboard/package.json dashboard/package-lock.json ./
RUN npm ci

COPY dashboard/ ./
# Overwrite any locally-present copy with the freshly generated client so the
# build does not depend on the gitignored files existing in the context.
COPY --from=gen /gen/trpc.ts /gen/zod.ts /gen/enums.ts ./src/api/generated/

ARG VITE_API_URL=""
ENV VITE_API_URL=${VITE_API_URL}
# SPA mode prerenders the shell to dist/client/index.html (configured via
# spa.prerender.outputPath in vite.config.ts); the Go server serves it as the
# 404/deep-link fallback.
RUN npm run build

# Build the Go binary on the native build platform and cross-compile to the
# target arch. CGO is disabled (pure-Go deps), so this is just a GOARCH switch
# and stays fast even when targeting arm64 from an amd64 host.
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine3.23@sha256:23f198931d4bd83b4f5a613bd75656257ae8bf832dcbc2db80e1050b5219ca2a AS go-builder

WORKDIR /src
COPY server/go.mod server/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY server/ ./
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -o /replayvod ./cmd/server

FROM alpine:3.23

WORKDIR /app

# hadolint ignore=DL3018
RUN apk upgrade --no-cache && \
    apk add --no-cache ca-certificates ffmpeg tzdata

COPY --from=go-builder /replayvod /app/replayvod
COPY --from=dashboard-builder /dashboard/dist/client /app/dashboard
COPY server/config.toml /app/config.toml
# Keep production mode even when a mounted config.toml enables development, so
# the published image never serves pprof or runs the tRPC dev watcher.
ENV DEVELOPMENT=false

RUN adduser -D -u 1000 appuser && \
    mkdir -p /app/data/videos /app/data/thumbnails /app/logs && \
    chown -R appuser:appuser /app

USER appuser

EXPOSE 8080

VOLUME ["/app/data", "/app/logs"]

CMD ["/app/replayvod"]
