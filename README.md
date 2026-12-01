# kiro2anthropic

**中文** | [English](./README.en.md)

把本机 [Kiro](https://kiro.dev)（AWS CodeWhisperer）的模型，以标准 **Anthropic Messages API** 暴露成本地一个 HTTP 端口，
供 Claude Code / 任何 Anthropic SDK 客户端直接使用。

单个 Go 二进制（约 11 MB），常驻内存约 25 MB，零配置：**直接读 `kiro-cli` 自己的凭据库**，不需要手工拷 token。

协议实现参考了哪些项目、它们各自的许可证、以及本项目依赖的第三方模块，见
[THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md)。

> **非官方项目**。本项目为个人作品，与 Amazon / AWS / Kiro 及 Anthropic 均无关联，未获其背书。
> `Kiro`、`Anthropic`、`Claude` 等名称归各自所有者。请自行确认符合你所在组织与上述服务的使用条款。

[![CI](https://github.com/miuiadmin/kiro2anthropic/actions/workflows/ci.yml/badge.svg)](https://github.com/miuiadmin/kiro2anthropic/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/miuiadmin/kiro2anthropic?display_name=tag)](https://github.com/miuiadmin/kiro2anthropic/releases)
[![Go Reference](https://pkg.go.dev/badge/kiro2anthropic.svg)](https://pkg.go.dev/kiro2anthropic)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)

## 为什么还要一个 kiro 代理

已有 `kiro2api`、`Kiro-Go`、`kiro.rs` 等项目，本项目的差异点只有三条：

1. **零配置**：不要求把 refresh token 粘进配置或网页表单，直接以只读方式打开 `~/Library/Application Support/kiro-cli/data.sqlite3`
   （以及 `~/.aws/sso/cache` 兜底）拿凭据，并用 AWS SSO OIDC 静默续期；刷新后还会**原地回写** CLI 的库，避免两边各持一份 refresh token 互相踢掉。
2. **只做一件事**：只实现 Anthropic Messages 协议（流式 / 非流式 / tool_use / thinking / images / count_tokens），不做多协议聚合、不带 Web 控制台、不引第三方依赖。
3. **部署形态单一**：`go build` 出一个静态二进制交给 launchd/systemd，明确**不支持也不提供容器化**——实测容器要多付 80 MB+ 内存，对单进程本地代理没有收益。

## 安装

```bash
git clone https://github.com/miuiadmin/kiro2anthropic && cd kiro2anthropic
make build                 # 产出 ./kiro2anthropic
./ops.sh install           # 交给平台的服务管理器：macOS launchd / Linux systemd --user
```

前提：本机已 `kiro-cli whoami` 登录成功（Enterprise IIC / Builder ID / Social 均可）。

`ops.sh` 按平台自动选择后端：macOS 写 `~/Library/LaunchAgents`，Linux 写
`~/.config/systemd/user/` 并 `systemctl --user enable --now`。若希望**未登录时也开机自启**，
在 Linux 上额外执行一次 `loginctl enable-linger "$USER"`。

协议实现参考 GitHub 活跃 Go 开源项目 `Quorinex/Kiro-Go` 与 `james-6-23/codex2api`（后者协议层移植自 `ZyphrZero/kiro.rs`），克隆在 `refs/`（已 gitignore，仅作对照，不参与构建）。

## 能力

| 能力 | 说明 |
|---|---|
| 凭据零手工 | 只读加载 `~/Library/Application Support/kiro-cli/data.sqlite3`（含 `profileArn`）/ `~/.aws/sso/cache`，到期前自动刷新 |
| 刷新策略 | 快路径走 AWS SSO OIDC（~200ms）；失败才回退 `kiro-cli whoami` 让 CLI 自己刷，避免请求被 CLI 阻塞 |
| 模型发现 | `GET /v1/models` 实时对接 Kiro `ListAvailableModels`（本机 24 个模型） |
| 协议 | `/v1/messages` 流式 SSE + 非流式 JSON、`tool_use`/`tool_result`、`thinking`（原生 `reasoningContentEvent` + `<thinking>` 回退）、图片、`/v1/messages/count_tokens` |
| 抗空闲超时 | 上游准备首字节期间，每 10s 向客户端发 `event: ping`，避免模型慢时客户端报 `Connection error` |
| 抗崩溃 | handler 级 panic 恢复；launchd `KeepAlive` 崩溃 5s 内自动拉起 |
| 熔断与重试 | 连接错误/5xx/429 重试一次（写出字节后绝不重试）；按模型熔断，连续 5 次失败开路 30s |
| 并发闸 | `MAX_CONCURRENCY`（默认 8）限流，超限 429 + `Retry-After` |
| 可观测 | 每请求一行 JSON 日志 + `X-Request-Id`；`/statusz`（无凭据）、`/metrics`（Prometheus 文本，需鉴权） |
| 令牌计数 | `/v1/messages/count_tokens` 按 Anthropic 启发式估算：拉丁 4 字符/token、CJK 1.5 字符/token、工具定义全量计入、图片按载荷大小折算（85–1600） |

## 安装为常驻服务（推荐）

```bash
cd kiro2anthropic
go build -o kiro2anthropic .
./ops.sh install      # 写 ~/Library/LaunchAgents 并 bootstrap，开机自启 + 崩溃重启
./ops.sh status       # launchd 状态 / 端口 / /health
./ops.sh test         # models + 流式 + 工具调用 三连自检
./ops.sh logs         # 跟踪日志
./ops.sh uninstall    # 停止并卸载（bootout 失败会显式报错，校验已卸载后才删 plist）
```

**API key 不再回落到公开默认值 `kiro-local-dev`**：

- 已设置 `KIRO_PROXY_API_KEY` 时直接用该值（不再写入文件）；
- 否则复用——没有就生成随机值写入——`~/.config/kiro2anthropic/api-key`（`0600`）；
- `plist` 本体含 key，因此也以 `0600` 写入；安装过程只打印 key 文件的路径，**从不打印 key 值**；
- 换 key：改这个文件（或导出 `KIRO_PROXY_API_KEY`）后重跑 `./ops.sh install`。

`./ops.sh test` 优先从**已安装的 plist** 解析 `KIRO_PROXY_API_KEY`（用 `plutil`，失败才回落到当前 shell 的环境变量），所以不必先把 key 导进 shell，也不会误用另一个 key 打空。

产物位置：

| 件 | 路径 |
|---|---|
| 服务定义 | `~/Library/LaunchAgents/dev.kiro2anthropic.plist`（`0600`，内含 key） |
| API key | `~/.config/kiro2anthropic/api-key`（`0600`；仅当未显式提供 `KIRO_PROXY_API_KEY` 时使用） |
| 日志 | `~/Library/Logs/kiro2anthropic.log`（超过 10 MB 时轮转为 `.log.1`，只保留一份） |
| 监听 | `127.0.0.1:18789`（仅回环，不对外） |
| 刷新后的令牌缓存 | `~/.cache/kiro2anthropic/token.json`（0600） |

日志不会无限增长：`./ops.sh install` 与 `./ops.sh restart` 在启动前检查日志大小，超过 10 MB 就把当前日志移为 `kiro2anthropic.log.1`（覆盖上一份，只保留一份）并重新打开空日志。

## 手动前台运行（调试用）

```bash
LISTEN_ADDR=127.0.0.1:18789 \
KIRO_PROXY_API_KEY="$(cat ~/.config/kiro2anthropic/api-key)" \
  ./kiro2anthropic
```

- `KIRO_PROXY_API_KEY` 为空则不校验（仅建议在完全可信环境）；`./ops.sh install` 生成的 key 就在上面的文件里。
- 请求头两种都认：`x-api-key: <key>` 或 `Authorization: Bearer <key>`。

## 部署形态：只做 Go 二进制 + launchd（不做容器化）

本服务**有意不做容器化**。实测同一进程：

| 形态 | 常驻内存（RSS） | 说明 |
|---|---|---|
| **Go 单二进制 + launchd** | **约 25 MB** | 当前线上形态，已稳定运行 |
| 容器（Docker/OrbStack） | 额外 +80 MB 起步 | 镜像层 + 容器运行时 + 独立网络栈，纯属为这一个进程多付一份开销 |

所以：

- **不要**再加 Dockerfile / 镜像打包 / compose；仓库里没有这些文件是刻意的。
- 部署只有一条路：`go build` 出单个静态二进制，交给 launchd 常驻（`./ops.sh install`）。
- 内存预算：**空载 RSS < 40 MB**。新增依赖或大缓冲前先想清楚，别把这条线踩破（`make stats` 可随时查看实测值）。
- 需要「多机 / 跨平台」时也是发二进制（`GOOS`/`GOARCH` 交叉编译），不是发镜像。

## 令牌估算的边界

Kiro 没有 `count_tokens` 端点，本代理只能估算，**返回值是近似值，不能作为计费依据**：

- 拉丁文本约 4 字符 = 1 token，CJK 约 1.5 字符 = 1 token（与 Anthropic 公开口径一致）。
- 工具定义按 name + description + JSON Schema 全量折算，并加 8 token/工具的固定开销。
- 图片没有尺寸信息，按 base64 解码后的字节数折算（1000 字节 ≈ 1 token），并夹在 Anthropic 的 85–1600 区间。
- 实测：20 个汉字 ≈ 14 token，40 个英文字符 = 10 token，1 个工具定义 ≈ 37 token。

## 可观测性

```bash
curl -s http://127.0.0.1:18789/statusz                      # 免鉴权，只含元信息
# key 来自 ./ops.sh install 生成的文件（或用你显式设置的 KIRO_PROXY_API_KEY）
curl -s -H "x-api-key: $(cat ~/.config/kiro2anthropic/api-key)" http://127.0.0.1:18789/metrics
```

指标前缀 `kiro_proxy_`：`requests_total{model,stream,status}`、`request_duration_seconds_sum/_count`、
`inflight_requests`、`upstream_errors_total{code}`。

日志为单行 JSON，含 `req_id`（与响应头 `X-Request-Id` 一致）、`dur_ms`、`stop_reason`、`usage`，
以及转换诊断 `ignored_params` / `stop_sequences_unsupported` / `dropped_images` / `repeat_truncated`。
单个日志文件超过 10 MB 时由 `./ops.sh install|restart` 轮转为 `.log.1`（保留一份，见上文“产物位置”）。

## 测试

服务端持有 `upstreamClient` 接口（`OpenStream` + `ListModels`），`server.NewWithUpstream` 可注入假上游，
因此 `/v1/messages` 的流式、非流式、错误映射、并发闸都是**离线单测**，不需要真机 Kiro 账号：

```bash
make test        # go test -race ./...，含上面全部用例
```

## refs/ 参考克隆

`refs/` 是两个上游开源实现的只读克隆（约 34 MB），已 gitignore、不参与构建与 lint。
协议细节移植完成后可以删除，需要时再拉：

```bash
make refs          # 查看占用
make refs-clean    # 删除 refs/（可随时重新 clone）
```

## 常见问题

| 现象 | 原因 | 处理 |
|---|---|---|
| 客户端报 `Connection error`，第一句就失败 | 代理进程没在跑（比如用 `nohup` 起，会随 shell 会话被回收） | `./ops.sh status`；用 `./ops.sh install` 交给 launchd |
| `/v1/*` 返回 401 | 客户端 key 与代理 key 不一致 | 从 `~/.config/kiro2anthropic/api-key`（0600）取当前 key，更新客户端配置；改过 key 后需 `./ops.sh restart` |
| 日志越滚越大 | 只有 `install`/`restart` 会轮转 | 定期 `./ops.sh restart`，或手工清理 `.log.1` |
| `This version of Kiro is no longer supported` | IDE 版本号过低被上游拒绝 | 已内置：从 `prod.download.desktop.kiro.dev` 拉最新版本号，6 小时刷新，兜底 `2.3.0` |
| 长任务最后一条请求很慢（分钟级） | 模型在生成超长输出（例如让它列举上千文件） | 正常现象，`message_start` 已即时下发，客户端不会超时 |

## 目录

```
main.go                     启动、信号处理
LICENSE                     MIT
ops.sh                      launchd 安装/状态/自检（含 key 文件、日志轮转）
Makefile                    构建/测试/格式化 + make stats（RSS 与二进制体积）
internal/auth/store.go      凭据加载、OIDC 刷新、上游请求头
internal/kiro/models.go     模型 ID 规范化、上下文窗口
internal/kiro/converter.go  Anthropic Messages → Kiro 请求
internal/kiro/eventstream.go AWS EventStream 帧解码
internal/kiro/stream.go     Kiro 事件 → Anthropic SSE / 非流式聚合
internal/kiro/client.go     ListAvailableModels、generateAssistantResponse
internal/server/server.go   HTTP 路由、流式保活、错误映射
```
