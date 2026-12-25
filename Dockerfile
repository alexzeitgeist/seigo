# syntax=docker/dockerfile:1.7

# Stages: web (frontend checks and build) -> source (backend sources with the
# built frontend) -> test (backend checks on SQLite and PostgreSQL) -> backend
# (static binary) -> runtime image. The binary is only built after the tests
# passed. Pass --build-arg RUN_TESTS=0 to build without running them.
ARG RUN_TESTS=1

FROM --platform=$BUILDPLATFORM oven/bun:1.4.0-alpine AS web
ARG RUN_TESTS
WORKDIR /src
COPY package.json bun.lock ./
COPY web/package.json ./web/package.json
RUN --mount=type=cache,target=/root/.bun/install/cache \
    bun install --frozen-lockfile
COPY web ./web
RUN if [ "$RUN_TESTS" = "1" ]; then bun run lint && bun run test; fi
RUN bun run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY --from=web /src/internal/webui/dist ./internal/webui/dist

# The storage tests need a PostgreSQL server besides SQLite. This stage starts
# a throwaway one for the duration of the test run, so the build needs nothing
# but Docker. It uses the PostgreSQL image of the upstream CI workflow and the
# Go toolchain of the source stage.
FROM --platform=$BUILDPLATFORM postgres:18-alpine AS test
ARG RUN_TESTS
ENV GOPATH=/go \
    GOCACHE=/root/.cache/go-build \
    GOFLAGS=-buildvcs=false \
    CGO_ENABLED=0 \
    PATH=/usr/local/go/bin:$PATH
COPY --from=source /usr/local/go /usr/local/go
WORKDIR /src
COPY --from=source /src /src
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    if [ "$RUN_TESTS" = "1" ]; then \
        go vet ./...; \
        install -d -o postgres -g postgres /tmp/pgdata /run/postgresql; \
        su postgres -c "initdb -D /tmp/pgdata -A trust -U seigo_test" >/dev/null; \
        su postgres -c "pg_ctl -D /tmp/pgdata -o '-c listen_addresses=127.0.0.1 -c fsync=off' -w start" >/dev/null; \
        su postgres -c "createdb -U seigo_test seigo_test"; \
        status=0; \
        SEIGO_TEST_POSTGRES_URL="postgres://seigo_test@127.0.0.1:5432/seigo_test?sslmode=disable" go test ./... || status=$?; \
        su postgres -c "pg_ctl -D /tmp/pgdata -m fast -w stop" >/dev/null; \
        [ "$status" -eq 0 ]; \
    fi; \
    date -u +%Y-%m-%dT%H:%M:%SZ > /tested

FROM source AS backend
ARG VERSION=dev
ARG COMMIT=unknown
ARG TARGETOS
ARG TARGETARCH
# Depending on the test stage makes every image build run the tests first.
COPY --from=test /tested /tested
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out/data && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/seigo ./cmd/seigo

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
ARG COMMIT=unknown
LABEL org.opencontainers.image.title="seigo" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}"
COPY --chown=nonroot:nonroot --from=backend /out/data /data
WORKDIR /data
COPY --from=backend /out/seigo /usr/local/bin/seigo
ENV SEIGO_ADDR=0.0.0.0:7346 \
    SEIGO_DATABASE_URL=sqlite:///data/seigo.db \
    SEIGO_SECRET_KEY_FILE=/data/seigo.key \
    SEIGO_COOKIE_SECURE=false
EXPOSE 7346
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/seigo"]
