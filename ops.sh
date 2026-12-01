#!/usr/bin/env bash
# kiro2anthropic 运维脚本（macOS launchd 常驻）
#
#   ./ops.sh install     安装并启动 launchd 服务（开机自启 + 崩溃自动重启）
#   ./ops.sh uninstall   停止并卸载服务
#   ./ops.sh status      查看服务状态 / 端口 / 健康检查
#   ./ops.sh restart     重启服务
#   ./ops.sh logs        跟踪日志
#   ./ops.sh test        跑一遍协议自检（models / 流式 / 工具调用）
#
# 安全默认：
#   * 只监听 127.0.0.1:18789（回环地址，不对外）。
#   * install 不再回落到公开默认值 "kiro-local-dev"：未提供 KIRO_PROXY_API_KEY
#     时复用/生成随机 key，写入 0600 的 ~/.config/kiro2anthropic/api-key，
#     plist 本体也以 0600 落盘（只打印文件路径，不打印值）。
#   * 日志超过 10MB 时在 install/restart 轮转为 <log>.1（只保留一份）。
set -uo pipefail

LABEL="dev.kiro2anthropic"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$DIR/kiro2anthropic"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
LOG="$HOME/Library/Logs/kiro2anthropic.log"
CONFIG_DIR="$HOME/.config/kiro2anthropic"
KEY_FILE="$CONFIG_DIR/api-key"
ADDR="127.0.0.1:18789"
UID_NUM="$(id -u)"
LOG_MAX_BYTES=$((10 * 1024 * 1024))
DOMAIN="gui/$UID_NUM/$LABEL"

# trim STRING -> STRING without leading/trailing whitespace.
trim() {
  local value="$1"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "$value"
}

# xml_escape STRING -> value safe to inline inside a plist <string>.
xml_escape() {
  printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'
}

# generate_key -> a random 32-byte hex secret (openssl preferred, /dev/urandom
# as a fallback). The value is only written to stdout, never logged.
generate_key() {
  local key=""
  if command -v openssl >/dev/null 2>&1; then
    key="$(openssl rand -hex 32 2>/dev/null || true)"
  fi
  if [ -z "$key" ]; then
    # head closes the pipe early, so ignore the resulting SIGPIPE status.
    key="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 48 || true)"
  fi
  if [ -z "$key" ]; then
    echo "错误：无法生成随机 API key（openssl 与 /dev/urandom 都不可用）" >&2
    return 1
  fi
  printf '%s' "$key"
}

# resolve_api_key -> prints the key on stdout.
# Order: $KIRO_PROXY_API_KEY, then the reused 0600 key file, then a fresh key
# persisted to the key file. Human-facing notices go to stderr so callers can
# capture the secret cleanly; the value itself is never printed.
resolve_api_key() {
  local key=""
  key="$(trim "${KIRO_PROXY_API_KEY:-}")"
  if [ -n "$key" ]; then
    echo "使用环境变量 KIRO_PROXY_API_KEY 中的 key（值不打印）" >&2
    printf '%s' "$key"
    return 0
  fi
  key=""
  if [ -f "$KEY_FILE" ]; then
    key="$(trim "$(head -n 1 "$KEY_FILE" 2>/dev/null || true)")"
  fi
  if [ -n "$key" ]; then
    chmod 600 "$KEY_FILE" 2>/dev/null || true
    echo "使用已存在的 API key 文件：$KEY_FILE (0600)" >&2
    printf '%s' "$key"
    return 0
  fi
  if ! key="$(generate_key)"; then
    return 1
  fi
  mkdir -p "$CONFIG_DIR"
  chmod 700 "$CONFIG_DIR" 2>/dev/null || true
  if ! (umask 077 && printf '%s\n' "$key" >"$KEY_FILE"); then
    echo "错误：无法写入 API key 文件：$KEY_FILE" >&2
    return 1
  fi
  chmod 600 "$KEY_FILE"
  echo "已生成随机 API key，写入 $KEY_FILE (0600)；plist 中的值取自该文件" >&2
  printf '%s' "$key"
}

# plist_api_key -> prints KIRO_PROXY_API_KEY stored in the installed plist.
# Returns non-zero when the plist is missing or has no such entry.
plist_api_key() {
  [ -f "$PLIST" ] || return 1
  local key=""
  if command -v plutil >/dev/null 2>&1; then
    key="$(plutil -extract EnvironmentVariables.KIRO_PROXY_API_KEY raw -o - "$PLIST" 2>/dev/null || true)"
    key="$(trim "$key")"
  fi
  if [ -z "$key" ]; then
    key="$(grep -A1 '<key>KIRO_PROXY_API_KEY</key>' "$PLIST" 2>/dev/null \
      | sed -n 's:.*<string>\(.*\)</string>.*:\1:p' \
      | head -n 1 || true)"
    key="$(trim "$key")"
  fi
  [ -n "$key" ] || return 1
  printf '%s' "$key"
}

# service_loaded -> success while launchd still knows about the label.
service_loaded() {
  launchctl print "$DOMAIN" >/dev/null 2>&1
}

# rotate_log -> keep one generation: oversized log becomes <log>.1, then a new
# empty log is opened. Called before (re)starting so the fresh process writes to
# a small file.
rotate_log() {
  [ -f "$LOG" ] || return 0
  local size
  size="$(wc -c <"$LOG" 2>/dev/null | tr -d '[:space:]')"
  case "$size" in
    '' | *[!0-9]*) return 0 ;;
  esac
  if [ "$size" -le "$LOG_MAX_BYTES" ]; then
    return 0
  fi
  local limit_mb
  limit_mb=$((LOG_MAX_BYTES / 1024 / 1024))
  rm -f "$LOG.1"
  mv -f "$LOG" "$LOG.1"
  : >"$LOG"
  if [ "$limit_mb" -gt 0 ]; then
    echo "日志超过 ${limit_mb}MB，已轮转为 $LOG.1（保留一份）"
  else
    echo "日志超过 ${LOG_MAX_BYTES} 字节，已轮转为 $LOG.1（保留一份）"
  fi
}

install_svc() {
  [ -x "$BIN" ] || { echo "缺少可执行文件，先 go build -o kiro2anthropic ."; exit 1; }
  mkdir -p "$HOME/Library/LaunchAgents" "$HOME/Library/Logs"

  local API_KEY
  if ! API_KEY="$(resolve_api_key)"; then
    exit 1
  fi
  if [ -z "$API_KEY" ]; then
    echo "错误：解析到的 API key 为空，拒绝安装" >&2
    exit 1
  fi
  if [ "$API_KEY" = "kiro-local-dev" ]; then
    echo "警告：正在使用公开占位 key kiro-local-dev，请改用随机 key" >&2
  fi

  rotate_log

  # umask 077: the plist holds the API key, so it must never be world-readable.
  (
    umask 077
    cat >"$PLIST" <<PLIST_EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key><array><string>$BIN</string></array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>LISTEN_ADDR</key><string>$ADDR</string>
    <key>KIRO_PROXY_API_KEY</key><string>$(xml_escape "$API_KEY")</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>5</integer>
  <key>ProcessType</key><string>Background</string>
  <key>StandardOutPath</key><string>$LOG</string>
  <key>StandardErrorPath</key><string>$LOG</string>
</dict>
</plist>
PLIST_EOF
  ) || { echo "错误：写入 $PLIST 失败" >&2; exit 1; }
  chmod 600 "$PLIST"

  launchctl bootout "$DOMAIN" 2>/dev/null || true
  sleep 1
  # A bootstrap can transiently fail right after bootout; retry once, then
  # report the failure instead of pretending the service is installed.
  if ! launchctl bootstrap "gui/$UID_NUM" "$PLIST"; then
    sleep 1
    if ! launchctl bootstrap "gui/$UID_NUM" "$PLIST"; then
      echo "错误：launchctl bootstrap $LABEL 失败（plist: $PLIST）" >&2
      exit 1
    fi
  fi
  sleep 2
  status_svc
}

uninstall_svc() {
  local bootout_err
  if service_loaded; then
    if ! bootout_err="$(launchctl bootout "$DOMAIN" 2>&1)"; then
      echo "错误：launchctl bootout $LABEL 失败：$bootout_err" >&2
      echo "未删除 $PLIST（服务可能仍在运行）" >&2
      exit 1
    fi
    sleep 1
  else
    echo "服务未注册（可能已卸载），跳过 bootout"
  fi

  # Only remove the plist once launchd confirms the job is gone. bootout returns
  # before the domain forgets the job, so give it a few short retries instead of
  # failing on the first transient hit (observed on macOS 15).
  local tries=0
  while service_loaded && [ "$tries" -lt 10 ]; do
    sleep 0.3
    tries=$((tries + 1))
  done
  if service_loaded; then
    echo "错误：$LABEL 仍处于已加载状态，拒绝删除 $PLIST" >&2
    exit 1
  fi
  rm -f "$PLIST"
  echo "已卸载 $LABEL"
}

status_svc() {
  echo "--- launchd ---"
  launchctl print "$DOMAIN" 2>/dev/null | grep -E '^\s*(state|pid|last exit code) ' || echo "(未注册)"
  echo "--- listener ---"
  lsof -nP -iTCP:18789 -sTCP:LISTEN 2>/dev/null | tail -n 1 || echo "(端口未监听)"
  echo "--- health ---"
  curl -sS -m 5 "http://$ADDR/health" || echo "(健康检查失败)"
  echo
}

restart_svc() {
  if ! service_loaded; then
    echo "服务未注册，先 ./ops.sh install" >&2
    exit 1
  fi
  rotate_log
  if ! launchctl kickstart -k "$DOMAIN"; then
    echo "错误：launchctl kickstart -k $LABEL 失败" >&2
    exit 1
  fi
  # SIGTERM lets the process drain for up to 30s, so the port is not free
  # immediately; the replacement then dies with "address already in use"
  # (observed). Wait for the LISTEN socket to disappear before returning.
  local tries=0
  while lsof -nP -iTCP:"${ADDR##*:}" -sTCP:LISTEN >/dev/null 2>&1 && [ "$tries" -lt 120 ]; do
    sleep 0.25
    tries=$((tries + 1))
  done
  sleep 2
  status_svc
}

test_svc() {
  # Prefer the key the running service actually uses: parse it from the
  # installed plist, and only fall back to this shell's environment.
  local KEY=""
  if ! KEY="$(plist_api_key)"; then
    if [ -n "${KIRO_PROXY_API_KEY:-}" ]; then
      KEY="$KIRO_PROXY_API_KEY"
      echo "提示：$PLIST 中没有 KIRO_PROXY_API_KEY，改用当前环境变量" >&2
    else
      echo "错误：无法确定 API key：$PLIST 未安装或不含该键，环境变量 KIRO_PROXY_API_KEY 也未设置" >&2
      exit 1
    fi
  fi
  local H=(-H "x-api-key: $KEY")
  echo "1) /v1/models →"
  curl -sS -m 10 "${H[@]}" "http://$ADDR/v1/models" | head -c 200; echo
  echo "2) 流式 opus-5.5 →"
  curl -sS -N -m 60 -X POST "http://$ADDR/v1/messages" "${H[@]}" -H 'Content-Type: application/json' \
    -d '{"model":"claude-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"Reply with exactly: PROXY_OK"}]}' \
    | grep -E 'text_delta|message_stop' | head -n 3
  echo "3) 工具调用 opus-5.5 →"
  curl -sS -m 60 -X POST "http://$ADDR/v1/messages" "${H[@]}" -H 'Content-Type: application/json' \
    -d '{"model":"claude-opus-5.5","max_tokens":128,"tools":[{"name":"get_weather","description":"Get weather by city","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"messages":[{"role":"user","content":"Call get_weather for Shenzhen."}]}' \
    | head -c 400; echo
}

case "${1:-status}" in
  install)   install_svc ;;
  uninstall) uninstall_svc ;;
  status)    status_svc ;;
  restart)   restart_svc ;;
  logs)      tail -f "$LOG" ;;
  test)      test_svc ;;
  *) echo "用法: $0 {install|uninstall|status|restart|logs|test}"; exit 2 ;;
esac
