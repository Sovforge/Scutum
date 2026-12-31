FROM node:22-alpine AS frontend
WORKDIR /app/frontend
COPY frontend/package*.json ./
RUN npm ci
COPY frontend/ ./
RUN npm run build

FROM golang:1.26-alpine AS builder
# Set by the release workflow (the tag); shown by /api/version.
ARG VERSION=dev
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /app/frontend/dist/ ./cmd/api/dist/
RUN CGO_ENABLED=0 go build \
    -ldflags="-s -w -X scutum/cmd/internal/handlers.Version=${VERSION}" \
    -o scutum ./cmd/api

FROM golang:1.26-alpine AS sbom
RUN apk add --no-cache curl
RUN curl -sSfL https://raw.githubusercontent.com/anchore/syft/main/install.sh | sh -s -- -b /usr/local/bin
WORKDIR /app
COPY --from=builder /app/go.mod /app/go.sum ./
RUN syft dir:/app -o cyclonedx-json=/app/sbom.json

# wireguard-go isn't a real apk package on Alpine (Scutum's own runtime
# fallback tries `apk add wireguard-go` when the kernel module is
# unavailable, e.g. inside an unprivileged container, and that always
# fails) — build the real upstream userspace implementation from source
# instead, so a plain `docker run` without the kernel module still works.
#
# Upstream pins old golang.org/x/crypto and x/net releases with known
# critical vulnerabilities, so build it with their latest versions instead
# of `go install …@latest`.
FROM golang:1.26-alpine AS wireguard-go
RUN set -eu; \
    src="$(go mod download -json golang.zx2c4.com/wireguard@latest | sed -n 's/^\t"Dir": "\(.*\)",$/\1/p')"; \
    cp -r "$src" /wireguard-go && chmod -R u+w /wireguard-go && cd /wireguard-go && \
    go get golang.org/x/crypto@latest golang.org/x/net@latest golang.org/x/sys@latest && \
    go mod tidy && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /go/bin/wireguard-go .

# Docker Compose runs Compose deployments against the mounted Docker or
# Podman socket. Alpine's docker-cli-compose package is built with an older
# Go and dependencies that carry critical vulnerabilities, so build Compose
# from source with the current Go and up-to-date golang.org/x modules. The
# standalone docker-compose binary needs no Docker CLI.
FROM golang:1.26-alpine AS compose
ARG COMPOSE_VERSION=v5.8.1
RUN set -eu; \
    src="$(go mod download -json github.com/docker/compose/v5@${COMPOSE_VERSION} | sed -n 's/^\t"Dir": "\(.*\)",$/\1/p')"; \
    cp -r "$src" /compose && chmod -R u+w /compose && cd /compose && \
    go get golang.org/x/net@latest golang.org/x/crypto@latest && \
    go mod tidy && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/docker/compose/v5/internal.Version=${COMPOSE_VERSION}" \
      -o /go/bin/docker-compose ./cmd

FROM alpine:3.23
# apk upgrade picks up security fixes newer than the base image (e.g. zlib).
# git is what GitOps sources clone and fetch with; iptables enforces network
# policies on the hub's forwarding path.
#
# The database clients are for backup/restore with DATABASE_URL pointing at
# PostgreSQL (pg_dump/pg_restore) or MySQL/MariaDB (mariadb-dump/mariadb).
# mariadb-client ships ~15 other tools (27 MB) Scutum never runs; they're
# deleted, but the package stays installed so scanners still see it.
# mariadb-connector-c adds caching_sha2_password, MySQL 8's default login.
RUN apk upgrade --no-cache && \
    apk add --no-cache curl wireguard-tools iproute2 iptables git postgresql18-client mariadb-client mariadb-connector-c && \
    for f in $(apk info -L mariadb-client | grep '^usr/bin/'); do \
      case "$f" in usr/bin/mariadb|usr/bin/mariadb-dump) ;; *) rm -f "/$f" ;; esac; \
    done
WORKDIR /app
# Keep data and secrets on the /data and /secrets volumes even when the
# container is started without these set.
ENV DATA_DIR=/data \
    SECRETS_DIR=/secrets
COPY --from=builder /app/scutum /app/scutum
COPY --from=sbom /app/sbom.json /app/sbom.json
COPY --from=wireguard-go /go/bin/wireguard-go /usr/local/bin/wireguard-go
COPY --from=compose /go/bin/docker-compose /usr/local/bin/docker-compose
LABEL org.opencontainers.image.title="Scutum" \
      org.opencontainers.image.description="Sovereign P2P infrastructure orchestration" \
      com.scutum.sbom="/app/sbom.json"
EXPOSE 8080
CMD ["./scutum"]
