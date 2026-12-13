# Image used for agent tool execution (sandbox.image). Add the toolchains
# your agents need. It runs with no network, a read-only root FS, no
# capabilities and a non-root user; keep it minimal anyway.
FROM golang:1.26-alpine
RUN apk add --no-cache bash git make python3 py3-pip nodejs npm ripgrep
ENV GOCACHE=/tmp/go-cache GOPATH=/tmp/go GOFLAGS=-mod=mod
WORKDIR /workspace
