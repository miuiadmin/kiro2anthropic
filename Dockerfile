# Multi-stage image for kiro-anthropic-proxy.
#
# Security defaults:
#   * LISTEN_ADDR is loopback-only (127.0.0.1:18789) so a container never
#     starts out reachable from other hosts/containers.
#   * Publishing the port therefore needs an explicit override:
#       -e LISTEN_ADDR=0.0.0.0:18789
#     That exposes the proxy on every interface reachable from the container.
#     Only do it behind your own network policy, TLS terminator and auth: the
#     proxy itself speaks plain HTTP and validates one shared API key for
#     /v1/*, while /statusz stays unauthenticated.
#
# The proxy reads kiro-cli credentials from the host, so run the container with
# read-only mounts for the credential files and always pass an API key; replace
# the placeholder below with a real secret (e.g. `openssl rand -hex 32`) or with
# the file written by ./ops.sh install (~/.config/kiro-anthropic-proxy/api-key):
#   docker run --rm -p 127.0.0.1:18789:18789 \
#     -e LISTEN_ADDR=0.0.0.0:18789 \
#     -e KIRO_PROXY_API_KEY=change-me-local-key \
#     -v "$HOME/Library/Application Support/kiro-cli:/data/kiro:ro" \
#     -v "$HOME/.aws:/home/app/.aws:ro" \
#     -e KIRO_SQLITE_PATH=/data/kiro/data.sqlite3 \
#     kiro-anthropic-proxy
#
# Build stage.
FROM golang:1.25-alpine AS build

WORKDIR /src

RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY main.go ./
COPY internal ./internal

ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.buildVersion=${VERSION}" \
    -o /out/kiro-anthropic-proxy .

# Runtime stage.
FROM alpine:3.22

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S app \
    && adduser -S -G app -h /home/app app

COPY --from=build /out/kiro-anthropic-proxy /usr/local/bin/kiro-anthropic-proxy

USER app
WORKDIR /home/app

# Loopback by default; override explicitly (see the header) to publish.
ENV LISTEN_ADDR=127.0.0.1:18789

EXPOSE 18789

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:18789/health || exit 1

ENTRYPOINT ["kiro-anthropic-proxy"]
