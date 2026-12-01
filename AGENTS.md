# AGENTS.md — kiro-anthropic-proxy

本文件是本仓库的项目级 agent 规范，叠加在用户全局 `~/.dsh/AGENTS.md` 之上。
项目定位：本机 Kiro（CodeWhisperer）→ Anthropic Messages API 的反向代理，Go 标准库为主，常驻 launchd。

## 构建 / 测试 / 格式化

```bash
make build        # 产物 ./kiro-anthropic-proxy（ldflags 注入 git describe 版本）
make test         # go test -race ./...（全量，含竞态检测）
make vet          # go vet ./...
make fmt          # gofmt -w 所有一方 .go 文件（跳过 refs/）
make lint         # golangci-lint run ./...
make stats        # 实测 RSS 与二进制体积（内存预算 < 40 MB）
make run          # 前台调试运行（LISTEN_ADDR 默认 127.0.0.1:18789）
```

- 提交前至少跑 `make fmt && make vet`；改动协议层时补 `go test ./internal/...`。
- 并行开发时**不要**执行 `go build -o`，避免抢占二进制；用 `go build ./...`（不落盘）或 `make test` 验证。
- 禁止引入新的第三方依赖：只用标准库 + `go.mod` 现有依赖。确实需要时先在报告里说明，不要直接改 `go.mod`。

## 文件边界

- 只修改任务分配给你的文件；不要格式化、重排或“顺手修”其他文件，其他 agent 可能正在并行编辑。
- `internal/auth`（凭据/刷新）、`internal/kiro`（协议转换/EventStream/流）、`internal/server`（HTTP 路由）边界清晰，改动保持职责单一。
- 导出的类型/函数必须有 doc comment；注释与日志一律英文。
- 协议行为（SSE 事件顺序、`tool_use`/`tool_result`、`thinking`、`ping` 保活）改动必须向前兼容 Anthropic Messages API。

## 凭据红线（硬性）

- **绝不**打印、返回或提交 token / secret / cookie / API key；日志只允许出现来源、region、profileArn、过期时间等元信息。
- 不读、不写、不复制 `~/.aws` 与 `~/.dsh/secrets` 下的任何凭据；`~/.dsh/.credentials.yaml` 只允许 `scripts/sync-dsh-profiles.sh` 按需补 key（且只报 key 名，不报值）。
- 不把任何真实凭据写进仓库、测试夹具或文档示例；示例统一用 `kiro-local-dev` 之类的占位值。
- 错误信息回给客户端时不得透传上游凭据或请求头。

## 部署形态：只做 Go 二进制 + launchd（**禁止容器化**）

这是本项目的硬约束，不是偏好：

- **不做容器化**：不新增 `Dockerfile`、`docker-compose`、镜像构建或 K8s 清单；仓库里没有这些文件是刻意的，不要"补回来"。
  理由：实测同一进程 **Go 二进制 RSS ≈ 25 MB**，套容器要多付 80 MB 起步（运行时 + 独立网络栈），对单进程本地代理纯属浪费。
- **唯一部署路径**：`go build` 出单个静态二进制 → `./ops.sh install` 交给 launchd（开机自启 + 崩溃重启）。
- **内存预算**：空载 RSS **< 40 MB**。新增依赖、加缓冲、加大并发前先估内存；`make stats` 可随时看实测 RSS 与二进制体积。
- **跨平台**也是发二进制（`GOOS`/`GOARCH` 交叉编译），不是发镜像。
- 若有人要求容器化，先回到本条说明理由并征得 Owner 同意，不要自行添加。

## 服务与运行环境

- **不要**重启、卸载或重新 bootstrap launchd 服务；线上排障只用 `./ops.sh status` / `./ops.sh logs` 等只读操作，需要重启用 `./ops.sh restart` 前先确认。
- 不碰 `~/.dsh` 下除 `profiles/<name>/cordis.patch.yml` 与 `.credentials.yaml` 之外的文件；脚本写这两个位置前必须 `cp -p` 备份。
- 默认监听回环地址；`KIRO_PROXY_API_KEY` 为空时不鉴权，仅限完全可信环境。

## refs/ 只读

- `refs/` 是上游参考克隆（Kiro-Go、codex2api），已 gitignore、不参与构建；**只读**，不修改、不格式化、不纳入 lint/test。
- 参考实现只用于对照协议细节，任何移植都要落到本仓库自己的代码风格与测试。

## DSH profile 同步

```bash
scripts/sync-dsh-profiles.sh --dry-run    # 只读预演
scripts/sync-dsh-profiles.sh              # 幂等注入 kiro-local 渠道
scripts/sync-dsh-profiles.sh --revert <timestamp>   # 回滚某次备份
```

- 脚本对 4 个 profile（acp/desktop/headless/web）逐个跳过已含 `kiro-local` 的文件；改动前备份为 `.bak-<timestamp>`。
- CC Switch 的「同步 DSH」会覆盖这些 profile，被冲掉后重跑本脚本即可。
