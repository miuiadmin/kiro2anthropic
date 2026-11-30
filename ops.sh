#!/usr/bin/env bash
# kiro-anthropic-proxy 运维脚本（macOS launchd 常驻）
#
#   ./ops.sh install     安装并启动 launchd 服务（开机自启 + 崩溃自动重启）
#   ./ops.sh uninstall   停止并卸载服务
#   ./ops.sh status      查看服务状态 / 端口 / 健康检查
#   ./ops.sh restart     重启服务
#   ./ops.sh logs        跟踪日志
#   ./ops.sh test        跑一遍协议自检（models / 流式 / 工具调用）
set -uo pipefail

LABEL="com.oppo.kiro-anthropic-proxy"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$DIR/kiro-anthropic-proxy"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
LOG="$HOME/Library/Logs/kiro-anthropic-proxy.log"
ADDR="127.0.0.1:18789"
KEY="${KIRO_PROXY_API_KEY:-kiro-local-dev}"
UID_NUM="$(id -u)"

install_svc() {
  [ -x "$BIN" ] || { echo "缺少可执行文件，先 go build -o kiro-anthropic-proxy ."; exit 1; }
  mkdir -p "$HOME/Library/LaunchAgents" "$HOME/Library/Logs"
  cat > "$PLIST" <<PLIST_EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key><array><string>$BIN</string></array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>LISTEN_ADDR</key><string>$ADDR</string>
    <key>KIRO_PROXY_API_KEY</key><string>$KEY</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>5</integer>
  <key>ProcessType</key><string>Background</string>
  <key>StandardOutPath</key><string>$LOG</string>
  <key>StandardErrorPath</key><string>$LOG</string>
</dict>
</plist>
PLIST_EOF
  chmod 644 "$PLIST"
  launchctl bootout "gui/$UID_NUM/$LABEL" 2>/dev/null || true
  sleep 1
  launchctl bootstrap "gui/$UID_NUM" "$PLIST"
  sleep 2
  status_svc
}

uninstall_svc() {
  launchctl bootout "gui/$UID_NUM/$LABEL" 2>/dev/null || true
  rm -f "$PLIST"
  echo "已卸载 $LABEL"
}

status_svc() {
  echo "--- launchd ---"
  launchctl print "gui/$UID_NUM/$LABEL" 2>/dev/null | grep -E '^\s*(state|pid|last exit code) ' || echo "(未注册)"
  echo "--- listener ---"
  lsof -nP -iTCP:18789 -sTCP:LISTEN 2>/dev/null | tail -n 1 || echo "(端口未监听)"
  echo "--- health ---"
  curl -sS -m 5 "http://$ADDR/health" || echo "(健康检查失败)"
  echo
}

restart_svc() {
  launchctl kickstart -k "gui/$UID_NUM/$LABEL" 2>/dev/null || { echo "服务未注册，先 ./ops.sh install"; exit 1; }
  sleep 2
  status_svc
}

test_svc() {
  H=(-H "x-api-key: $KEY")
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
