# Multi-stage image for kiro-anthropic-proxy.
#
# The proxy reads kiro-cli credentials from the host, so run the container with
# read-only mounts for the credential files, for example:
#   docker run --rm -p 18789:18789 \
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

ENV LISTEN_ADDR=0.0.0.0:18789

EXPOSE 18789

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:18789/health || exit 1

ENTRYPOINT ["kiro-anthropic-proxy"]
