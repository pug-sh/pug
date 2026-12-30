# syntax=docker/dockerfile:1
#
# One parameterized image per pug role, and one with the whole CLI. `CMD` selects which
# ./cmd/<CMD> main to compile; the runtime target selects the filesystem shape:
#   pug:                  --build-arg CMD=pug               --target migrate
#   pug-server:           --build-arg CMD=server            --target app
#   pug-worker-events:    --build-arg CMD=workers/events    --target worker
#   pug-migrate-postgres: --build-arg CMD=migrate/postgres  --target migrate
#
# --build-arg VERSION=0.0.72 stamps the pug release into the binary, which CheckCompatibility
# reports as server_version; with VERSION unset, CheckCompatibility reports none.
#
# app target     = distroless + binary only (server, scheduler and jobs read nothing from schema/).
# worker target  = distroless + binary + schema/nats (each worker role built here reads
#                  schema/nats/consumers.yaml at startup via GetConsumerConfigByName).
# migrate target = distroless + binary + schema/ (migrate roles and the CLI read these from WORKDIR).
# The sqlc query files under schema/postgres/queries are build-time only, omitted everywhere.
#
# Multi-arch (amd64 + arm64) via Go cross-compilation: the build stage runs on the
# native builder arch ($BUILDPLATFORM) and cross-compiles to $TARGETARCH (no QEMU).

ARG CMD=server

# ---- build ----
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS build
WORKDIR /src

# Module download as its own cached layer (only re-runs when go.mod/go.sum change).
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

ARG CMD
ARG VERSION
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X github.com/pug-sh/pug/internal/version.Release=${VERSION}" -o /out/app ./cmd/${CMD}

# ---- app runtime: binary only (reads nothing from schema/) ----
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS app
WORKDIR /app
COPY --from=build /out/app /app/app
# Documents the default server port (PUG_SERVER_PORT). Informational only.
EXPOSE 3000
USER nonroot:nonroot
ENTRYPOINT ["/app/app"]

# ---- worker runtime: binary + nats config (schema/nats) ----
# Workers are NATS consumers (no HTTP port). Each reads schema/nats/consumers.yaml at
# startup (GetConsumerConfigByName), resolved relative to cwd, so WORKDIR must stay /app.
# The whole schema/nats dir is copied for simplicity; streams.yaml rides along but is read
# only by the migrate/nats role, not by workers.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS worker
WORKDIR /app
COPY --from=build /src/schema/nats ./schema/nats
COPY --from=build /out/app /app/app
USER nonroot:nonroot
ENTRYPOINT ["/app/app"]

# ---- migrate runtime: binary + schema assets ----
# WORKDIR must stay /app so the migrate roles resolve schema/ relative to cwd.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS migrate
WORKDIR /app
COPY --from=build /src/schema/postgres/migrations   ./schema/postgres/migrations
COPY --from=build /src/schema/clickhouse/migrations ./schema/clickhouse/migrations
COPY --from=build /src/schema/nats                  ./schema/nats
COPY --from=build /out/app /app/app
USER nonroot:nonroot
ENTRYPOINT ["/app/app"]
