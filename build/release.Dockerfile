# syntax=docker/dockerfile:1
#
# Used by GoReleaser (dockers_v2 in .goreleaser.yaml) for releases. GoReleaser
# has already compiled the binaries, so this only copies the right one in:
# $TARGETPLATFORM is a folder like linux/amd64 in GoReleaser's build context.
# Keep the runtime part identical to the final stage of the root Dockerfile.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/lb /usr/local/bin/lb
COPY deploy/config.docker.yaml /etc/universal-lb/config.yaml
ENV ULB_CONFIG=/etc/universal-lb/config.yaml
WORKDIR /var/lib/universal-lb
EXPOSE 8080 9090
HEALTHCHECK --interval=15s --timeout=4s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/lb", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/lb"]
