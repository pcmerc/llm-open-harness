# Image used for agent tool execution (sandbox.image). Add the toolchains
# your agents need. It runs with no network, a read-only root FS, no
# capabilities and a non-root user; keep it minimal anyway.
ARG BASE_IMAGE=public.ecr.aws/docker/library/golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1
FROM ${BASE_IMAGE}
ARG VERSION=""
LABEL org.opencontainers.image.title="llm-open-harness sandbox" \
      org.opencontainers.image.description="Tool-execution image for llm-open-harness sandboxes (sandbox.image)" \
      org.opencontainers.image.source="https://github.com/pcmerc/llm-open-harness" \
      org.opencontainers.image.licenses="GPL-3.0-or-later" \
      org.opencontainers.image.version="${VERSION}"
RUN apk add --no-cache bash git make python3 py3-pip nodejs npm ripgrep
ENV GOCACHE=/tmp/go-cache GOPATH=/tmp/go GOFLAGS=-mod=mod
WORKDIR /workspace
USER 65534:65534
