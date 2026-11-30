# kiro-anthropic-proxy

轻量 Go 本地网关：自动读取本机 `kiro-cli`（Enterprise IAM Identity Center）凭据，把 Kiro 模型以标准 **Anthropic Messages API** 暴露给本地 DSH / Claude Code 等客户端。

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
cd kiro-anthropic-proxy
go build -o kiro-anthropic-proxy .
./ops.sh install      # 写 ~/Library/LaunchAgents 并 bootstrap，开机自启 + 崩溃重启
./ops.sh status       # launchd 状态 / 端口 / /health
./ops.sh test         # models + 流式 + 工具调用 三连自检
./ops.sh logs         # 跟踪日志
./ops.sh uninstall    # 卸载
```

产物位置：

| 件 | 路径 |
|---|---|
| 服务定义 | `~/Library/LaunchAgents/com.oppo.kiro-anthropic-proxy.plist` |
| 日志 | `~/Library/Logs/kiro-anthropic-proxy.log` |
| 监听 | `127.0.0.1:18789`（仅回环，不对外） |
| 刷新后的令牌缓存 | `~/.cache/kiro-anthropic-proxy/token.json`（0600） |

## 手动前台运行（调试用）

```bash
LISTEN_ADDR=127.0.0.1:18789 KIRO_PROXY_API_KEY=kiro-local-dev ./kiro-anthropic-proxy
```

- `KIRO_PROXY_API_KEY` 为空则不校验（仅建议在完全可信环境）。
- 请求头两种都认：`x-api-key: <key>` 或 `Authorization: Bearer <key>`。

## 接入 DSH

四个 profile 的 `~/.dsh/profiles/<acp|desktop|headless|web>/cordis.patch.yml` 已写入 `kiro-local` 渠道（`Kiro 本地代理`），`~/.dsh/.credentials.yaml` 的 `refs.KIRO_LOCAL_API_KEY` 存 key。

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
curl -s -H 'x-api-key: kiro-local-dev' http://127.0.0.1:18789/metrics
```

指标前缀 `kiro_proxy_`：`requests_total{model,stream,status}`、`request_duration_seconds_sum/_count`、
`inflight_requests`、`upstream_errors_total{code}`。

日志为单行 JSON，含 `req_id`（与响应头 `X-Request-Id` 一致）、`dur_ms`、`stop_reason`、`usage`，
以及转换诊断 `ignored_params` / `stop_sequences_unsupported` / `dropped_images` / `repeat_truncated`。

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
| DSH 报 `Connection error`，第一句就失败 | 代理进程没在跑（早期用 `nohup` 起，会随 shell 会话被回收） | `./ops.sh status`；用 `./ops.sh install` 交给 launchd |
| `This version of Kiro is no longer supported` | IDE 版本号过低被上游拒绝 | 已内置：从 `prod.download.desktop.kiro.dev` 拉最新版本号，6 小时刷新，兜底 `2.3.0` |
| 模型列表里看不到「Kiro 本地代理」 | ① 该 profile 没写渠道；② 会话在配置改动前就启动了 | 检查 4 个 profile 文件；重启 DSH 应用或新开会话 |
| 长任务最后一条请求很慢（分钟级） | 模型在生成超长输出（例如让它列举上千文件） | 正常现象，`message_start` 已即时下发，客户端不会超时 |

## 目录

```
main.go                     启动、信号处理
ops.sh                      launchd 安装/状态/自检
internal/auth/store.go      凭据加载、OIDC 刷新、上游请求头
internal/kiro/models.go     模型 ID 规范化、上下文窗口
internal/kiro/converter.go  Anthropic Messages → Kiro 请求
internal/kiro/eventstream.go AWS EventStream 帧解码
internal/kiro/stream.go     Kiro 事件 → Anthropic SSE / 非流式聚合
internal/kiro/client.go     ListAvailableModels、generateAssistantResponse
internal/server/server.go   HTTP 路由、流式保活、错误映射
```
