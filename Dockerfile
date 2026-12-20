# syntax=docker/dockerfile:1
#
# Builds the load balancer image from source:
#
#   docker build -t unilb .
#   docker run --rm -p 8080:8080 -e UNILB_BACKENDS=http://host.docker.internal:9001 \
#     -e UNILB_ADMIN_TOKEN=$(openssl rand -hex 24) unilb
#
# Releases don't use this file: GoReleaser builds the binaries once and
# build/release.Dockerfile only copies them in (see docs/deployment.md).

# Base images are pinned by digest (the exact bytes), not just by tag, so
# nobody can swap them under us. Dependabot proposes digest updates weekly.

# ---- Stage 1: compile ----------------------------------------------------
# --platform=$BUILDPLATFORM runs the Go compiler natively on the build machine
# and cross-compiles to the target (GOOS/GOARCH): much faster than emulating
# an ARM CPU to build an ARM image.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src

# Dependencies first: this layer is cached until go.mod/go.sum change, so
# editing code doesn't re-download modules.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    export CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH && \
    go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/unilb ./cmd/unilb && \
    go build -trimpath -ldflags="-s -w" -o /out/testbackend ./cmd/testbackend

# ---- Optional: a fake backend for demos and tests ------------------------
#   docker build --target demo-backend -t unilb-demo-backend .
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS demo-backend
COPY --from=build /out/testbackend /usr/local/bin/testbackend
ENTRYPOINT ["/usr/local/bin/testbackend"]

# ---- Stage 2: the image you run (the default target) ---------------------
# distroless/static: no shell, no package manager, no curl. Only our binary,
# CA certificates and timezone data (about 2 MB). Fewer programs inside means
# less for an attacker to use. ":nonroot" runs as user 65532, not root.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/unilb /usr/local/bin/unilb
COPY deploy/config.docker.yaml /etc/unilb/config.yaml
ENV UNILB_CONFIG=/etc/unilb/config.yaml
# Created owned by the nonroot user: the local HTTPS certificate authority
# and the AI feedback dataset are written here. Mount a volume on it to keep
# them when the container is replaced (or devices must trust a new CA).
ENV UNILB_DATA_DIR=/var/lib/unilb
WORKDIR /var/lib/unilb
EXPOSE 8080 8443 9090
# No curl in the image, so the binary checks itself.
HEALTHCHECK --interval=15s --timeout=4s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/unilb", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/unilb"]
