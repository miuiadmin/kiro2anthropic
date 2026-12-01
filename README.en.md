# kiro2anthropic

[中文](./README.md) | **English**

Expose the models your local [Kiro](https://kiro.dev) (AWS CodeWhisperer) installation already has
as a standard **Anthropic Messages API** endpoint on localhost, usable by Claude Code or any
Anthropic SDK client.

One Go binary (~11 MB on disk, ~25 MB RSS), zero configuration: it reads **`kiro-cli`'s own
credential store**, so there is no token to copy around.

The projects whose protocol behaviour was studied, their licences, and this project's
build-time dependencies are listed in [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).

> **Unofficial project.** This is a personal work, not affiliated with or endorsed by Amazon, AWS,
> Kiro, or Anthropic. `Kiro`, `Anthropic` and `Claude` are trademarks of their respective owners.
> Check that your use complies with your organisation's policy and those services' terms.

[![CI](https://github.com/miuiadmin/kiro2anthropic/actions/workflows/ci.yml/badge.svg)](https://github.com/miuiadmin/kiro2anthropic/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/miuiadmin/kiro2anthropic?display_name=tag)](https://github.com/miuiadmin/kiro2anthropic/releases)
[![Go Reference](https://pkg.go.dev/badge/kiro2anthropic.svg)](https://pkg.go.dev/kiro2anthropic)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)

## Why yet another Kiro proxy

`kiro2api`, `Kiro-Go` and `kiro.rs` already exist. This one differs in exactly three ways:

1. **Zero configuration.** You do not paste a refresh token into a config file or a web form. The
   proxy opens `~/Library/Application Support/kiro-cli/data.sqlite3` read-only (with
   `~/.aws/sso/cache` as a fallback), renews through AWS SSO OIDC, and **writes the rotated token
   back** into the CLI's database so the two never hold competing refresh tokens.
2. **One job only.** It implements the Anthropic Messages protocol (streaming, non-streaming,
   `tool_use`, extended thinking, images, `count_tokens`). No multi-protocol aggregation, no web
   console, no third-party dependencies.
3. **One deployment shape.** `go build` produces a static binary that launchd (or systemd) keeps
   alive. Containers are deliberately **not** supported: measured, they add 80 MB+ of RSS to a
   single-process loopback proxy for no isolation benefit.

## Install

Prebuilt binaries for macOS, Linux and Windows (amd64/arm64) are attached to
[Releases](https://github.com/miuiadmin/kiro2anthropic/releases).

```bash
# from source
git clone https://github.com/miuiadmin/kiro2anthropic && cd kiro2anthropic
make build                 # produces ./kiro2anthropic
./ops.sh install           # macOS: hand it to launchd (start at login, restart on crash)
```

Prerequisite: `kiro-cli whoami` already succeeds on this machine (Enterprise IAM Identity Center,
AWS Builder ID, or social sign-in all work).

`ops.sh` picks the platform supervisor automatically: launchd on macOS, `systemd --user` on Linux
(it writes `~/.config/systemd/user/dev.kiro2anthropic.service` and runs
`systemctl --user enable --now`). On Linux, run `loginctl enable-linger "$USER"` once if you want the
service to start at boot without an interactive login.

The protocol layer was written with reference to the Go projects
[`Quorinex/Kiro-Go`](https://github.com/Quorinex/Kiro-Go) and
[`james-6-23/codex2api`](https://github.com/james-6-23/codex2api) (the latter ports
[`ZyphrZero/kiro.rs`](https://github.com/ZyphrZero/kiro.rs)). They are cloned into `refs/` as
read-only references, gitignored, and never built.

## Capabilities

| Capability | Detail |
|---|---|
| No manual credentials | Loads `~/Library/Application Support/kiro-cli/data.sqlite3` (including `profileArn`) or `~/.aws/sso/cache`, refreshing before expiry |
| Refresh strategy | Fast path is AWS SSO OIDC (~200 ms); only on failure does it fall back to `kiro-cli whoami` so a request is never blocked by the CLI |
| Model discovery | `GET /v1/models` proxies Kiro's `ListAvailableModels` live |
| Protocol | `/v1/messages` streaming SSE and non-streaming JSON, `tool_use`/`tool_result`, thinking (native `reasoningContentEvent` plus a `<thinking>` fallback), images, `/v1/messages/count_tokens` |
| No idle timeouts | While the upstream prepares its first byte the proxy sends `event: ping` every 10 s, so slow models do not surface as `Connection error` |
| Crash resilience | Per-handler panic recovery; launchd `KeepAlive` restarts a dead process within 5 s |
| Retry and circuit breaker | Connect errors, 5xx and 429 retry once (never after bytes were written); per-model breaker opens for 30 s after 5 consecutive failures |
| Concurrency gate | `MAX_CONCURRENCY` (default 8); overflow returns 429 with `Retry-After` |
| Observability | One JSON log line per request plus `X-Request-Id`; `/statusz` (credential-free) and `/metrics` (Prometheus text, authenticated) |
| Token counting | `/v1/messages/count_tokens` uses Anthropic's heuristics: ~4 Latin chars/token, ~1.5 CJK chars/token, full tool definitions, images estimated from payload size (clamped to 85–1600) |

## Run as a service (recommended)

```bash
cd kiro2anthropic
go build -o kiro2anthropic .
./ops.sh install      # writes ~/Library/LaunchAgents and bootstraps: start at login, restart on crash
./ops.sh status       # launchd state / port / /health
./ops.sh test         # models + streaming + tool-call smoke test
./ops.sh logs         # follow the log
./ops.sh uninstall    # stop and remove (fails loudly if bootout fails; verifies before deleting)
```

**The API key never falls back to a public default:**

- if `KIRO_PROXY_API_KEY` is set, that value is used (and not written to disk);
- otherwise the proxy reuses, or generates, `~/.config/kiro2anthropic/api-key` (`0600`);
- the plist embeds the key, so it is written `0600` too; installation prints only the path, **never
  the value**;
- rotating the key means editing that file (or exporting `KIRO_PROXY_API_KEY`) and re-running
  `./ops.sh install`.

`./ops.sh test` resolves the key from the **installed plist** first (`plutil`, falling back to the
current shell), so you do not have to export it and cannot accidentally probe with a stale one.

Files on disk:

| Item | Path |
|---|---|
| Service definition | `~/Library/LaunchAgents/dev.kiro2anthropic.plist` (`0600`, embeds the key) |
| API key | `~/.config/kiro2anthropic/api-key` (`0600`; only when `KIRO_PROXY_API_KEY` is not set) |
| Log | `~/Library/Logs/kiro2anthropic.log` (rotated to `.log.1` past 10 MB, one generation kept) |
| Listen address | `127.0.0.1:18789` (loopback only) |
| Cached refreshed token | `~/.cache/kiro2anthropic/token.json` (`0600`) |

## Run in the foreground (debugging)

```bash
LISTEN_ADDR=127.0.0.1:18789 \
KIRO_PROXY_API_KEY="$(cat ~/.config/kiro2anthropic/api-key)" \
  ./kiro2anthropic
```

- An empty `KIRO_PROXY_API_KEY` disables authentication entirely — only for a fully trusted host.
- Either header works: `x-api-key: <key>` or `Authorization: Bearer <key>`.

## Deployment shape: a Go binary plus launchd, never a container

Containers are intentionally unsupported. Measured on the same process:

| Shape | Resident memory | Note |
|---|---|---|
| **Go binary + launchd** | **~25 MB** | Current production shape, stable |
| Container (Docker/OrbStack) | +80 MB minimum | Image layer, runtime and its own network stack — pure overhead for one loopback process |

Therefore:

- Do **not** add a Dockerfile, image build or compose file; their absence is deliberate.
- The only supported deployment is a single static binary kept alive by launchd/systemd.
- Memory budget: **idle RSS < 40 MB**. Think twice before adding a dependency or a large buffer;
  `make stats` prints the measured RSS and binary size at any time.
- Cross-platform means cross-compiling (`GOOS`/`GOARCH`), not shipping images.

## Limits of the token estimate

Kiro has no `count_tokens` endpoint, so the proxy can only estimate. **The result is approximate and
must not be used for billing.**

- Latin text is ~4 characters per token, CJK ~1.5 characters per token (matching Anthropic's
  published guidance).
- Tool definitions count in full (name, description, JSON Schema) plus a fixed 8-token overhead each.
- Images carry no dimensions, so they are estimated from decoded base64 payload size (~1000 bytes
  per token) and clamped to Anthropic's 85–1600 range.
- Measured: 20 Han characters ≈ 14 tokens, 40 ASCII characters = 10 tokens, one tool definition ≈ 37.

## Observability

```bash
curl -s http://127.0.0.1:18789/statusz                      # unauthenticated, metadata only
curl -s -H "x-api-key: $(cat ~/.config/kiro2anthropic/api-key)" http://127.0.0.1:18789/metrics
```

Metrics use the `kiro_proxy_` prefix: `requests_total{model,stream,status}`,
`request_duration_seconds_sum/_count`, `inflight_requests`, `upstream_errors_total{code}`.

Logs are single-line JSON with `req_id` (matching the `X-Request-Id` response header), `dur_ms`,
`stop_reason`, `usage`, and conversion diagnostics `ignored_params`, `stop_sequences_unsupported`,
`dropped_images`, `repeat_truncated`.

## Tests

The HTTP layer holds an `upstreamClient` interface (`OpenStream` + `ListModels`), so
`server.NewWithUpstream` can inject a fake upstream. Streaming, non-streaming, error mapping and the
concurrency gate are therefore covered by **offline unit tests** that need no real Kiro account:

```bash
make test        # go test -race ./..., includes the cases above
```

## `refs/` reference clones

`refs/` holds read-only clones of the two upstream projects (~34 MB). They are gitignored and take
no part in builds or linting. Once the protocol details are ported they can be dropped and
re-cloned on demand:

```bash
make refs          # show usage
make refs-clean    # delete refs/
```

## FAQ

| Symptom | Cause | Fix |
|---|---|---|
| Client reports `Connection error` on the very first turn | The proxy is not running (for example started with `nohup`, which dies with its shell) | `./ops.sh status`; use `./ops.sh install` to hand it to launchd |
| `/v1/*` returns 401 | Client key differs from the proxy key | Read the current key from `~/.config/kiro2anthropic/api-key` (`0600`) and update the client; `./ops.sh restart` after rotating |
| `This version of Kiro is no longer supported` | Upstream rejects an outdated IDE version string | Built in: the latest version is fetched from `prod.download.desktop.kiro.dev`, refreshed every 6 hours, falling back to `2.3.0` |
| The last request of a long task takes minutes | The model is generating an unusually long output (e.g. listing thousands of files) | Expected: `message_start` is emitted immediately, so clients do not time out |

## Layout

```
main.go                     startup and signal handling
ops.sh                      launchd install/status/self-test (key file, log rotation)
Makefile                    build/test/format plus `make stats` (RSS and binary size)
internal/auth/store.go      credential loading, OIDC refresh, upstream request headers
internal/kiro/models.go     model ID normalization, context windows
internal/kiro/converter.go  Anthropic Messages -> Kiro request
internal/kiro/eventstream.go AWS EventStream frame decoding
internal/kiro/stream.go     Kiro events -> Anthropic SSE / non-streaming aggregation
internal/kiro/client.go     ListAvailableModels, generateAssistantResponse
internal/server/server.go   HTTP routing, stream keep-alive, error mapping
```

## License

MIT — see [LICENSE](./LICENSE).
