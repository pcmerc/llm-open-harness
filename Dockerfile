FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/harness-server ./cmd/harness-server && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/harness ./cmd/harness

# The server needs the docker CLI to launch sandboxes. Point DOCKER_HOST at a
# rootless Docker daemon or a socket proxy that only permits container APIs.
FROM docker:29-cli
RUN addgroup -S -g 10001 harness && adduser -S -u 10001 -G harness harness && \
    mkdir -p /data/workspaces && chown -R harness:harness /data
COPY --from=build /out/ /usr/local/bin/
USER 10001:10001
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/harness-server"]
CMD ["-config", "/etc/harness/harness.yaml", "-json-logs"]
