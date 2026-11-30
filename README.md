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
