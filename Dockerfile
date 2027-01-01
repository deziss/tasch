# syntax=docker/dockerfile:1

# Multi-stage build: the toolchain never ships. The runtime image below has no Go, no source,
# and no build cache — only the stripped binary Makefile's own `build` target produces, so a
# container build and `make build` yield the same artifact.

# The same Go release CI tests with. Base images are pinned by digest; Dependabot updates them.
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
WORKDIR /src

# Dependencies before source so `go mod download` is cached across builds that only touch code.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Mirrors Makefile's `build` target exactly (CGO_ENABLED=0, -trimpath, the same -ldflags) rather
# than reinventing it, so `docker build` and `make build` cannot silently drift into producing
# different binaries. VERSION and COMMIT are passed as build args because the two are meant to
# have different provenance: VERSION is the repo's own VERSION file, COMMIT is this build
# context's git SHA, and neither is reliably available from *inside* the image, which has no
# .git directory once the layer is built.
ARG VERSION=0.0.0-docker
ARG COMMIT=unknown
ARG BUILD_DATE
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w \
    -X github.com/deziss/tasch/internal/version.Version=${VERSION} \
    -X github.com/deziss/tasch/internal/version.Commit=${COMMIT} \
    -X github.com/deziss/tasch/internal/version.BuildDate=${BUILD_DATE}" \
    -o /out/tasch ./cmd/tasch

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache ca-certificates && \
    addgroup -S tasch && adduser -S tasch -G tasch && \
    mkdir -p /etc/tasch /var/lib/tasch && chown -R tasch:tasch /var/lib/tasch

COPY --from=builder /out/tasch /usr/bin/tasch
COPY configs/config.docker.yaml /etc/tasch/config.yaml

# 7946 gossip, 50051 gRPC, 9090 health/metrics/Prometheus, 8080 the optional Connect HTTP API
# that Aerie talks to. All four are documented in README.md's Endpoints and Config sections.
EXPOSE 7946 50051 9090 8080

# BoltDB persistence (~/.tasch/tasch.db by default) needs a writable, and ideally durable, home.
# HOME picks it up without a config change: internal/config.DefaultPath and the store both
# resolve against it.
ENV HOME=/var/lib/tasch
VOLUME ["/var/lib/tasch"]

USER tasch
WORKDIR /var/lib/tasch

# No ENTRYPOINT: `tasch` alone prints usage, so the compose file's `command:` (or an operator's
# `docker run ... tasch start --config ...`) says what to run rather than this image assuming.
ENTRYPOINT ["/usr/bin/tasch"]
CMD ["start", "--config", "/etc/tasch/config.yaml"]

# --- What this image cannot do ---
#
# `--cpus` and `--memory` become real cgroup v2 limits only under the systemd unit
# (packaging/tasch.service), which delegates a cgroup subtree to the daemon so it can create
# per-job children in it. A plain container has no such delegation — cgroup v2 refuses to hand
# controllers to the children of a cgroup that already holds other processes, i.e. this
# container's own PID 1 — so a job's --cpus/--memory here is bookkeeping only, not an enforced
# cap. `sandbox.mode` for namespace isolation also generally needs privileges (or Docker's
# --privileged / added capabilities) this image does not request by default. Read SECURITY.md
# before running anything untrusted in this container the way you would before running it under
# a bare `tasch start`.
