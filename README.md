# kiro2anthropic

把本机 [Kiro](https://kiro.dev)（AWS CodeWhisperer）的模型，以标准 **Anthropic Messages API** 暴露成本地一个 HTTP 端口，
供 DSH / Claude Code / 任何 Anthropic SDK 客户端直接使用。

单个 Go 二进制（约 11 MB），常驻内存约 25 MB，零配置：**直接读 `kiro-cli` 自己的凭据库**，不需要手工拷 token。

> **非官方项目**。本项目为个人作品，与 Amazon / AWS / Kiro 及 Anthropic 均无关联，未获其背书。
> `Kiro`、`Anthropic`、`Claude` 等名称归各自所有者。请自行确认符合你所在组织与上述服务的使用条款。

## 为什么还要一个 kiro 代理

已有 `kiro2api`、`Kiro-Go`、`kiro.rs` 等项目，本项目的差异点只有三条：

1. **零配置**：不要求把 refresh token 粘进配置或网页表单，直接以只读方式打开 `~/Library/Application Support/kiro-cli/data.sqlite3`
   （以及 `~/.aws/sso/cache` 兜底）拿凭据，并用 AWS SSO OIDC 静默续期；刷新后还会**原地回写** CLI 的库，避免两边各持一份 refresh token 互相踢掉。
2. **只做一件事**：只实现 Anthropic Messages 协议（流式 / 非流式 / tool_use / thinking / images / count_tokens），不做多协议聚合、不带 Web 控制台、不引第三方依赖。
3. **部署形态单一**：`go build` 出一个静态二进制交给 launchd/systemd，明确**不支持也不提供容器化**——实测容器要多付 80 MB+ 内存，对单进程本地代理没有收益。

## 安装

```bash
git clone https://github.com/<you>/kiro2anthropic && cd kiro2anthropic
make build                 # 产出 ./kiro2anthropic
./ops.sh install           # macOS：交给 launchd 常驻（开机自启 + 崩溃重启）
```

前提：本机已 `kiro-cli whoami` 登录成功（Enterprise IIC / Builder ID / Social 均可）。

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
| 服务定义 | `~/Library/LaunchAgents/com.oppo.kiro2anthropic.plist`（`0600`，内含 key） |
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

## 接入 DSH

四个 profile 的 `~/.dsh/profiles/<acp|desktop|headless|web>/cordis.patch.yml` 已写入 `kiro-local` 渠道（`Kiro 本地代理`），`~/.dsh/.credentials.yaml` 的 `refs.KIRO_LOCAL_API_KEY` 存 key。

> 两边 key 必须一致：`scripts/sync-dsh-profiles.sh` 补 `refs.KIRO_LOCAL_API_KEY` 时依次取 `KIRO_LOCAL_API_KEY` → `KIRO_PROXY_API_KEY` → `~/.config/kiro2anthropic/api-key`，所以 `./ops.sh install` 之后再跑一次同步脚本即可，不会退回到公开的 `kiro-local-dev`。只有三处都取不到时才用占位值并给出 warning。

给 HAPI 用的 `--profile acp`、桌面端 `desktop`、`headless`、`web` 都已覆盖。临时验证可用叠加补丁：

```bash
dsh --profile headless --patch ./dsh-kiro-opus.yml --permission-mode read-only \
  "列出本目录 .go 文件并按行数排序，最后输出 OPUS_DSH_VERIFIED"
```

> ⚠️ **CC Switch 会覆盖 profile**：点 CC Switch 的「同步 DSH」时，它会重写上面四个 `cordis.patch.yml`，把 `kiro-local` 冲掉。被冲掉后重跑一次下面的补丁脚本即可（或把 kiro-local 也录进 CC Switch 的 DSH 渠道）。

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

## 全渠道模型速度实测

`scripts/bench-dsh-channels.py` 会从 `dsh --profile <p> --dump-config` 自动读出**所有渠道**及其模型，
用各渠道自己的原生协议直连打点，不依赖 DSH 进程：

| 渠道 | api | 端点 |
|---|---|---|
| `gateway` | `openai-responses` | `POST {base}/responses` |
| `shadow` | `anthropic-messages` | `POST {base}/v1/messages` |
| `gateway-copy` | `google-generative-ai` | `POST {base}/models/{m}:streamGenerateContent?alt=sse` |
| `cc-switch-xiaomi-mi-mo` | `openai-completions` | `POST {base}/chat/completions` |
| `kiro-local` | `anthropic-messages` | `POST {base}/v1/messages` |

```bash
./scripts/bench-dsh-channels.py                          # 5 渠道 37 模型，顺序跑
./scripts/bench-dsh-channels.py --channels shadow        # 只测一个渠道
./scripts/bench-dsh-channels.py --concurrency 2          # 加速（TTFT 会受影响）
```

- **TPS** = `输出token / 首token→末token耗时`，不含排队与首字延迟；**TTFT** 单独列。
- token 数取自各协议自己的 usage 块（`usage.output_tokens` / `response.completed` /
  `completion_tokens` / `usageMetadata.candidatesTokenCount`）。
- 若整条响应挤在一两个 SSE chunk 里，首末差会失真，此时脚本改用总耗时并标 `~粗流`。
- key 从 `~/.dsh/.credentials.yaml` 的 `refs` 读取，只在内存使用，不打印。

2026-12-01 实测（37 模型，31 成 6 败，单次采样，顺序执行）：

| 渠道 | 成功/总数 | 中位 TPS | 最高 TPS | 中位 TTFT |
|---|---:|---:|---:|---:|
| `gateway-copy`（Gemini 直连） | 3/3 | 161.4 | 163.7 | 1680ms |
| `shadow`（自建网关） | 12/15 | 120.5 | 267.8 | 1081ms |
| `kiro-local`（Kiro 反代） | 12/12 | 100.6 | 339.0 | 1729ms |
| `gateway`（模型网关） | 4/4 | 51.6 | 56.0 | 3624ms |
| `cc-switch-xiaomi-mi-mo` | 0/3 | — | — | — |

分渠道明细：

| 渠道 | 模型 | TPS | TTFT |
|---|---|---:|---:|
| gateway-copy | gemini-3.1-flash-lite-preview | 163.7 | 1.7s |
| gateway-copy | gemini-4-hydrogen | 161.4 | 1.5s |
| gateway-copy | gemini-4-neon | 117.6 | 6.2s |
| shadow | deepseek-v4-flash-aipm | 267.8 | 0.85s |
| shadow | deepseek-v4-flash-dev | 257.5 | 0.92s |
| shadow | qwen4-max-aipm | 168.5 | 1.1s |
| shadow | qwen3.8-flash-aipm | 156.2 | 1.0s |
| shadow | glm-5.3-glm | 143.5 | 1.1s |
| shadow | glm-5.3-flash-glm | 142.2 | 1.0s |
| shadow | glm-5.4-glm | 98.9 | 1.3s |
| shadow | glm-5.3-dev | 97.8 | 0.58s |
| shadow | gemini-4-argon-aipm | 89.8 | 4.2s |
| shadow | glm-5.3-flash-dev | 77.8 | 1.9s |
| shadow | qwen3.8-max-aipm | 57.5 | 1.3s |
| shadow | kimi-k3-aipm | 28.7 | 1.1s |
| kiro-local | grok-4.7 | 339.0 | 1.9s |
| kiro-local | claude-sonnet-4.6 | 150.1 | 1.7s |
| kiro-local | claude-haiku-5.5 | 123.8 | 1.5s |
| kiro-local | claude-opus-5 | 119.9 | 2.9s |
| kiro-local | claude-opus-4.8 | 118.7 | 3.2s |
| kiro-local | claude-sonnet-5.5 | 100.9 | 1.1s |
| kiro-local | auto | 100.2 | 1.4s |
| kiro-local | gpt-6.2-astra | 82.0 | 1.8s |
| kiro-local | claude-opus-4.7 | 80.5 | 1.7s |
| kiro-local | claude-opus-5.5 | 77.3 | 2.1s |
| kiro-local | claude-sonnet-5 | 72.4 | 1.7s |
| kiro-local | gpt-6-luna | 46.6 | 1.7s |
| gateway | gpt-6.1-terra | 56.0 | 4.7s |
| gateway | gpt-6.2-astra | 52.0 | 6.8s |
| gateway | gpt-6.1-sol | 51.3 | 2.6s |
| gateway | gpt-6.2-sol | 50.9 | 2.2s |

失败项与原因（都已实测确认）：

| 渠道 | 模型 | 原因 |
|---|---|---|
| `cc-switch-xiaomi-mi-mo` | mimo-v2.6-pro / flash / pro-ultraspeed | `HTTP 402 Payment Required` — 账号无余额，整个渠道不可用 |
| `shadow` | gemini-3.8-flash-aipm、kimi-k3-dev | 上游 400「模型在当前区域未开通，请到模型广场确认开通区域」 |
| `shadow` | deepseek-v4-flash-hlf | 上游 503 `model_not_found`：svip 组下无该模型的可用渠道 |

跨渠道对照：同一个 `gpt-6.2-astra`，走 `gateway`（OpenAI Responses）52.0 TPS / TTFT 6.8s，
走 `kiro-local`（Kiro 反代）82.0 TPS / TTFT 1.8s —— 是两套完全不同的上游，同名不同源。

## 常见问题## 常见问题

| 现象 | 原因 | 处理 |
|---|---|---|
| DSH 报 `Connection error`，第一句就失败 | 代理进程没在跑（早期用 `nohup` 起，会随 shell 会话被回收） | `./ops.sh status`；用 `./ops.sh install` 交给 launchd |
| `/v1/*` 返回 401 | 客户端 key 与代理 key 不一致（改过 key 文件 / plist 里是旧值） | `./ops.sh install` 重写 plist，或 `scripts/sync-dsh-profiles.sh` 让 DSH 用同一个 key |
| 日志越滚越大 | 只有 `install`/`restart` 会轮转 | 定期 `./ops.sh restart`，或手工清理 `.log.1` |
| `This version of Kiro is no longer supported` | IDE 版本号过低被上游拒绝 | 已内置：从 `prod.download.desktop.kiro.dev` 拉最新版本号，6 小时刷新，兜底 `2.3.0` |
| 模型列表里看不到「Kiro 本地代理」 | ① 该 profile 没写渠道；② 会话在配置改动前就启动了 | 检查 4 个 profile 文件；重启 DSH 应用或新开会话 |
| 长任务最后一条请求很慢（分钟级） | 模型在生成超长输出（例如让它列举上千文件） | 正常现象，`message_start` 已即时下发，客户端不会超时 |

## 目录

```
main.go                     启动、信号处理
ops.sh                      launchd 安装/状态/自检（含 key 文件、日志轮转）
Makefile                    构建/测试/格式化 + make stats（RSS 与二进制体积）
scripts/sync-dsh-profiles.sh 把 kiro-local 渠道与 key 同步进 DSH profiles
internal/auth/store.go      凭据加载、OIDC 刷新、上游请求头
internal/kiro/models.go     模型 ID 规范化、上下文窗口
internal/kiro/converter.go  Anthropic Messages → Kiro 请求
internal/kiro/eventstream.go AWS EventStream 帧解码
internal/kiro/stream.go     Kiro 事件 → Anthropic SSE / 非流式聚合
internal/kiro/client.go     ListAvailableModels、generateAssistantResponse
internal/server/server.go   HTTP 路由、流式保活、错误映射
```
