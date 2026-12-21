# syntax=docker/dockerfile:1
#
# Server images. Targets:
#   server          (default) server + CLI + the docker CLI, for sandbox.mode: docker
#   server-minimal  server + CLI on distroless, for kubernetes/firecracker/none
#
#   docker build -t harness-server .
#   docker build --target server-minimal -t harness-server:minimal .
#
# Base images come from public.ecr.aws (Docker's official images, same
# digests as Docker Hub) and gcr.io, pinned by digest; Dependabot keeps them
# current.

# Override to build from a registry mirror; keep the same digests.
ARG GO_IMAGE=public.ecr.aws/docker/library/golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1
ARG DISTROLESS_IMAGE=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG DOCKER_CLI_IMAGE=public.ecr.aws/docker/library/docker:29-cli@sha256:7033d6e9290fd5ef08d3844decb87257ec87670a62865d5be57f8fa10bbb3a08

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS TARGETARCH
ARG VERSION="" COMMIT="" DATE=""
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    pkg=github.com/pcmerc/llm-open-harness/internal/version && \
    ldflags="-s -w -buildid= -X $pkg.Version=${VERSION} -X $pkg.Commit=${COMMIT} -X $pkg.Date=${DATE}" && \
    for b in harness-server harness; do \
      CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -buildvcs=false -ldflags="$ldflags" -o /out/$b ./cmd/$b || exit 1; \
    done && \
    mkdir -p /out/data/workspaces

# Distroless: no shell or package manager; runs as uid 65532.
FROM ${DISTROLESS_IMAGE} AS server-minimal
ARG VERSION=""
LABEL org.opencontainers.image.title="llm-open-harness server (minimal)" \
      org.opencontainers.image.description="Agent harness server without the docker CLI (sandbox.mode kubernetes, firecracker or none)" \
      org.opencontainers.image.source="https://github.com/pcmerc/llm-open-harness" \
      org.opencontainers.image.licenses="GPL-3.0-or-later" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/harness-server /out/harness /usr/local/bin/
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
WORKDIR /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=6s --start-period=20s CMD ["/usr/local/bin/harness-server", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/harness-server"]
CMD ["-config", "/etc/harness/harness.yaml", "-json-logs"]

# The server needs the docker CLI to launch sandboxes. Point DOCKER_HOST at a
# rootless Docker daemon or a socket proxy that only permits container APIs.
FROM ${DOCKER_CLI_IMAGE} AS server
ARG VERSION=""
LABEL org.opencontainers.image.title="llm-open-harness server" \
      org.opencontainers.image.description="Agent harness server with the docker CLI (sandbox.mode docker)" \
      org.opencontainers.image.source="https://github.com/pcmerc/llm-open-harness" \
      org.opencontainers.image.licenses="GPL-3.0-or-later" \
      org.opencontainers.image.version="${VERSION}"
RUN addgroup -S -g 10001 harness && adduser -S -u 10001 -G harness harness && \
    mkdir -p /data/workspaces && chown -R harness:harness /data
COPY --from=build /out/harness-server /out/harness /usr/local/bin/
USER 10001:10001
WORKDIR /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=6s --start-period=20s CMD ["/usr/local/bin/harness-server", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/harness-server"]
CMD ["-config", "/etc/harness/harness.yaml", "-json-logs"]
