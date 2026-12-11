# --- Build stage ---
FROM golang:1.27.4-alpine AS deps

RUN apk add --no-cache git

# The builder and daemon-builder stages compile at the same time inside the 4 GB
# X99 dind (CHE-731): cap each go build to 2 compiles and ~1 GiB per process.
ENV GOFLAGS=-p=2 GOMEMLIMIT=1GiB

WORKDIR /src

# Cache dependencies
COPY server/go.mod server/go.sum ./server/
RUN --mount=type=cache,target=/go/pkg/mod cd server && go mod download

# The server binaries and the daemon cross-builds are separate stages so
# BuildKit compiles them at the same time (CHE-3983).
FROM deps AS builder

# Copy server source
COPY server/ ./server/

RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/migrate ./cmd/migrate
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/maintenance ./cmd/maintenance
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/backfill_task_usage_hourly ./cmd/backfill_task_usage_hourly
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/backfill_codex_usage_cache ./cmd/backfill_codex_usage_cache
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/backfill_issue_created_via ./cmd/backfill_issue_created_via

# Build binaries
ARG VERSION=dev
ARG BUILD=
ARG COMMIT=unknown
ARG DATE=unknown
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/agent_secrets ./cmd/agent_secrets
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/rekey_secrets ./cmd/rekey_secrets
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod cd server && CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=${VERSION} -X main.build=${BUILD} -X main.commit=${COMMIT}" -o bin/server ./cmd/server

FROM deps AS daemon-builder

COPY server/ ./server/
COPY scripts/build-daemon-binaries.sh ./scripts/
ARG VERSION=dev
ARG BUILD=
ARG COMMIT=unknown
ARG DATE=unknown
# One build step for the CLI and the daemon builds served to daemons, so the
# image's own multica and the downloadable ones cannot drift apart.
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod VERSION="${VERSION}" BUILD="${BUILD}" COMMIT="${COMMIT}" DATE="${DATE}" sh scripts/build-daemon-binaries.sh /src/server/bin/daemon-binaries \
    && cp "server/bin/daemon-binaries/multica-linux-$(cd server && go env GOARCH)" server/bin/multica

# --- Runtime stage ---
FROM alpine:3.24

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app

COPY --from=builder /src/server/bin/server .
COPY --from=daemon-builder /src/server/bin/multica .
COPY --from=daemon-builder /src/server/bin/daemon-binaries ./daemon-binaries
COPY --from=builder /src/server/bin/migrate .
COPY --from=builder /src/server/bin/maintenance .
COPY --from=builder /src/server/bin/backfill_task_usage_hourly .
COPY --from=builder /src/server/bin/backfill_codex_usage_cache .
COPY --from=builder /src/server/bin/backfill_issue_created_via .
COPY --from=builder /src/server/bin/agent_secrets .
COPY --from=builder /src/server/bin/rekey_secrets .
COPY server/migrations/ ./migrations/
COPY LICENSE NOTICE ./
# /app is the server root (/app/server is the server binary), so the ee
# LICENSE sits at ee/LICENSE, as it does under server/ in the repository.
COPY server/ee/LICENSE ./ee/LICENSE
COPY docker/entrypoint.sh docker/entrypoint.cd.sh .
RUN sed -i 's/\r$//' entrypoint.sh entrypoint.cd.sh && chmod +x entrypoint.sh entrypoint.cd.sh

EXPOSE 8080

ENTRYPOINT ["./entrypoint.sh"]
